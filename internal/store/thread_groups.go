package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// ErrEmptyThreadGroupName is returned when a create or rename supplies a
// name that is blank once trimmed. A nameless row is the one state the
// sidebar cannot render, so it is refused at the accessor rather than
// stored and papered over by every reader.
var ErrEmptyThreadGroupName = errors.New("store: thread group name is required")

// ErrThreadGroupGone is what a move INTO a group reports when the group
// resolves to no project: it was deleted (usually by a second client racing
// this move) or it belongs to another project. Both are the same refusal to
// the user, so they share one message.
var ErrThreadGroupGone = errors.New("store: that group no longer exists in this project")

// ErrThreadGone is what a group move reports when a named thread
// matched nothing (it was deleted under the caller), and what execution
// reports for a deleted thread kept as a holder (CheckThreadExecutionAccess).
var ErrThreadGone = errors.New("store: that thread no longer exists")

// ThreadGroup is a named, collapsible sidebar row gathering threads of ONE
// project (migration v76; spec: docs/specs/sidebar-thread-groups.md).
//
// It is not a thread: it has a name and nothing else of its own. It is
// not pinnable; its members pin as threads do (migration v139). Its status,
// activity, and sort position are bubbled from its members, so nothing
// here is derived or cached.
type ThreadGroup struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

// threadGroupColumns is the column list scanThreadGroup expects, in order.
const threadGroupColumns = `id, project_id, name, created_at, updated_at`

func scanThreadGroup(scanner interface{ Scan(...any) error }) (ThreadGroup, error) {
	var g ThreadGroup
	if err := scanner.Scan(&g.ID, &g.ProjectID, &g.Name, &g.CreatedAt, &g.UpdatedAt); err != nil {
		return ThreadGroup{}, err
	}
	return g, nil
}

// ListThreadGroups reads every group in the store. The sidebar loads it
// once beside ListThreads and buckets by project itself, so there is no
// per-project read: the table holds one row per user-created group, not
// one per thread.
func (s *Store) ListThreadGroups() (_ []ThreadGroup, err error) {
	rows, err := s.reader().Query(
		`SELECT ` + threadGroupColumns + ` FROM thread_groups ORDER BY project_id, created_at, id`,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list thread groups: %w", err)
	}
	defer closeRows(rows, "store: list thread groups", &err)

	out := []ThreadGroup{}
	for rows.Next() {
		g, err := scanThreadGroup(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan thread group: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetThreadGroup reads one group. Every mutator here reads the row back
// through it so the caller renders exactly what was written.
func (s *Store) GetThreadGroup(id string) (ThreadGroup, error) {
	row := s.reader().QueryRow(
		`SELECT `+threadGroupColumns+` FROM thread_groups WHERE id = ?`, id,
	)
	g, err := scanThreadGroup(row)
	if err != nil {
		return ThreadGroup{}, fmt.Errorf("store: get thread group %s: %w", id, err)
	}
	return g, nil
}

// CreateThreadGroup returns the named group of that project, inserting it
// when the project has none. The id is minted here rather than taken from
// the caller: nothing outside this package has a reason to choose one, and
// the wire is not a place to accept a primary key from.
//
// A name identifies a group inside its project (migration v105), so every
// creator resolves before it inserts and two callers naming the same new
// group end up in one group rather than in two rows a reader cannot tell
// apart.
func (s *Store) CreateThreadGroup(projectID, name string) (ThreadGroup, error) {
	group, _, err := s.EnsureThreadGroup(projectID, name)
	return group, err
}

// EnsureThreadGroup is CreateThreadGroup reporting whether this call
// inserted the group, for a creator that resolves a new thread's group
// before the thread exists and takes back a group it made when the thread
// is not made (DropEmptyThreadGroup).
func (s *Store) EnsureThreadGroup(projectID, name string) (group ThreadGroup, made bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ThreadGroup{}, false, fmt.Errorf("store: begin ensure thread group %q: %w", name, err)
	}
	defer rollbackTx(tx, "store: ensure thread group", &err)
	if group, made, err = ensureThreadGroup(tx, projectID, name); err != nil {
		return ThreadGroup{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return ThreadGroup{}, false, fmt.Errorf("store: commit ensure thread group %q: %w", name, err)
	}
	return group, made, nil
}

// DropEmptyThreadGroup deletes the group if no thread is in it and reports
// whether it did: a group a thread joined meanwhile stays.
func (s *Store) DropEmptyThreadGroup(id string) (bool, error) {
	result, err := s.db.Exec(`DELETE FROM thread_groups
	  WHERE id = ?1 AND NOT EXISTS (SELECT 1 FROM threads WHERE group_id = ?1)`, id)
	if err != nil {
		return false, fmt.Errorf("store: drop empty thread group %s: %w", id, err)
	}
	dropped, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: drop empty thread group %s: %w", id, err)
	}
	return dropped > 0, nil
}

// ensureThreadGroup is the resolve-or-insert itself, inside a transaction so
// two callers naming one new group cannot both read "none" and both insert:
// a group a thread's organize patch has to create is created inside that
// patch's transaction, so a later refusal takes it with it. The bool reports
// whether this call inserted the row, which is what tells a caller to
// announce a new sidebar group.
func ensureThreadGroup(exec *sql.Tx, projectID, name string) (ThreadGroup, bool, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ThreadGroup{}, false, ErrEmptyThreadGroupName
	}
	existing, found, err := findThreadGroupByName(exec, projectID, trimmed)
	if err != nil {
		return ThreadGroup{}, false, err
	}
	if found {
		return existing, false, nil
	}
	created, err := insertThreadGroup(exec, projectID, trimmed)
	if err != nil {
		return ThreadGroup{}, false, err
	}
	return created, true, nil
}

// findThreadGroupByName reads the named group of one project, matching case
// insensitively exactly as the unique index does.
func findThreadGroupByName(exec sqlQueryer, projectID, name string) (ThreadGroup, bool, error) {
	group, err := scanThreadGroup(exec.QueryRow(
		`SELECT `+threadGroupColumns+` FROM thread_groups
		  WHERE project_id = ? AND name = ? COLLATE NOCASE`, projectID, name))
	if errors.Is(err, sql.ErrNoRows) {
		return ThreadGroup{}, false, nil
	}
	if err != nil {
		return ThreadGroup{}, false, fmt.Errorf("store: find thread group %q in project %s: %w", name, projectID, err)
	}
	return group, true, nil
}

func insertThreadGroup(exec sqlExecutor, projectID, trimmed string) (ThreadGroup, error) {
	now := nowMillis()
	group := ThreadGroup{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Name:      trimmed,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if _, err := exec.Exec(
		`INSERT INTO thread_groups (id, project_id, name, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		group.ID, group.ProjectID, group.Name, group.CreatedAt, group.UpdatedAt,
	); err != nil {
		return ThreadGroup{}, fmt.Errorf("store: create thread group in project %s: %w", projectID, err)
	}
	return group, nil
}

// RenameThreadGroup overwrites the display name and advances updated_at:
// a rename IS a change to the group itself.
func (s *Store) RenameThreadGroup(id, name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ErrEmptyThreadGroupName
	}
	result, err := s.db.Exec(
		`UPDATE thread_groups SET name = ?, updated_at = ? WHERE id = ?`,
		trimmed, nowMillis(), id,
	)
	if err != nil {
		return fmt.Errorf("store: rename thread group %s: %w", id, err)
	}
	return requireRowsAffected(result, fmt.Sprintf("store: rename thread group %s", id))
}

// DeleteThreadGroup removes the group and ungroups its members, active
// and archived alike, and returns every member row as it now stands. A
// thread leaving a group loses its pin and becomes standalone, so the
// members are ungrouped in the same transaction before the group row goes:
// the placement CHECK would refuse the FK's ON DELETE SET NULL on a row
// still grouped. No thread is deleted.
func (s *Store) DeleteThreadGroup(id string) (_ []Thread, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: begin delete thread group %s: %w", id, err)
	}
	defer rollbackTx(tx, "store: delete thread group", &err)

	members, err := queryIDs(tx,
		`UPDATE threads SET pinned_at = NULL, pin_group = NULL, group_id = NULL, placement = 'standalone'
		  WHERE group_id = ? RETURNING id`, id)
	if err != nil {
		return nil, fmt.Errorf("store: unpin members of thread group %s: %w", id, err)
	}
	result, err := tx.Exec(`DELETE FROM thread_groups WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("store: delete thread group %s: %w", id, err)
	}
	if err := requireRowsAffected(result, fmt.Sprintf("store: delete thread group %s", id)); err != nil {
		return nil, err
	}
	rows := []Thread{}
	if len(members) > 0 {
		if rows, err = listThreadsByIDTx(tx, members); err != nil {
			return nil, fmt.Errorf("store: read back members of deleted thread group %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit delete thread group %s: %w", id, err)
	}
	return rows, nil
}

// SetThreadGroup is the ONE writer of threads.group_id. It moves each
// named thread into groupID, or out of any group when groupID is "".
//
// The rows it wrote are read back inside the same transaction and
// returned, so the caller renders exactly what landed rather than a
// second snapshot that a concurrent writer could have moved on from.
//
// Three properties are structural rather than prevalidated:
//
//   - The project subquery refuses a cross-project move. An unknown group
//     resolves to no project and matches nothing, so it fails the same way
//     (ErrThreadGroupGone).
//   - Every named id must have been updated, or the whole call fails and
//     rolls back. A partial multi-select move is not a state the sidebar
//     could explain.
//   - A standing agent is refused by a move INTO a group
//     (ErrStandingAgentGrouped): its own row is a container. A thread one
//     spawned joins a group like any other.
//   - A move into a group makes the row grouped; an ungroup makes a row
//     that was grouped standalone and leaves the placement of a row that
//     was not alone (thread_placement.go).
//   - A row that changes group loses its pin in the same statement: a
//     thread starts unpinned in a group it joins, and a thread leaving a
//     group leaves its pin behind. A row whose group does not change keeps
//     its pin, so a bulk selection naming members already in the
//     destination, or never-grouped rows in an ungroup, leaves their pins
//     alone.
//
// Each row comes back with how the move took it across the sidebar
// listing (ThreadMove): an owned worker moved into a group joins it.
func (s *Store) SetThreadGroup(threadIDs []string, groupID string) (_ []ThreadMove, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: begin thread group move: %w", err)
	}
	defer rollbackTx(tx, "store: thread group move", &err)

	ids := uniqueNonEmptyStrings(threadIDs)
	before, err := threadsListedTx(tx, ids)
	if err != nil {
		return nil, err
	}
	var ended []endedRun
	if err := setThreadGroupTx(tx, ids, groupID, &ended); err != nil {
		return nil, err
	}
	moves := []ThreadMove{}
	if len(ids) > 0 {
		if moves, err = threadMovesTx(tx, ids, before); err != nil {
			return nil, fmt.Errorf("store: read back moved threads: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit thread group move: %w", err)
	}
	s.noteRunsEnded(ended)
	return moves, nil
}

// setThreadGroupTx is the move inside the caller's transaction, which is
// where its refusals belong: ApplyThreadOrganize writes a title and a pin
// around it under the same all-or-nothing rule, and each caller reads back
// what it needs. A worker grouped ends its nudges' runs (endNudgeRunsTx),
// added to ended, which the caller reports once it commits.
func setThreadGroupTx(tx *sql.Tx, threadIDs []string, groupID string, ended *[]endedRun) error {
	ids := uniqueNonEmptyStrings(threadIDs)

	// Every right-hand side reads the row as it was before the UPDATE, so
	// the pin CASEs compare against the old group_id.
	const groupSQL = `UPDATE threads
   SET group_id = ?, placement = 'grouped',
       pinned_at = CASE WHEN group_id IS ? THEN pinned_at END,
       pin_group = CASE WHEN group_id IS ? THEN pin_group END
 WHERE id = ?
   AND project_id = (SELECT project_id FROM thread_groups WHERE id = ?)`
	const ungroupSQL = `UPDATE threads
   SET group_id = NULL,
       placement = CASE WHEN group_id IS NULL THEN placement ELSE 'standalone' END,
       pinned_at = CASE WHEN group_id IS NULL THEN pinned_at END,
       pin_group = CASE WHEN group_id IS NULL THEN pin_group END
 WHERE id = ?`

	for _, id := range ids {
		// Group membership is store-only metadata, so it needs no action
		// lock. Check inside this writer transaction to serialize it with a
		// transfer reservation; a stale client cannot revive the old row.
		if err := checkThreadTransferAccess(tx, id); err != nil {
			return err
		}
		if err := checkThreadNotDeleting(tx, id); err != nil {
			return err
		}
		var (
			result sql.Result
			err    error
		)
		if groupID == "" {
			result, err = tx.Exec(ungroupSQL, id)
		} else {
			if err := refuseAgentGroupingTx(tx, id); err != nil {
				return err
			}
			result, err = tx.Exec(groupSQL, groupID, groupID, groupID, id, groupID)
		}
		if err != nil {
			return fmt.Errorf("store: set thread group for %s: %w", id, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: set thread group for %s: %w", id, err)
		}
		if affected == 0 {
			if err := threadGroupMoveRefusal(tx, id); err != nil {
				return fmt.Errorf("store: set thread group for %s: %w", id, err)
			}
			continue
		}
		runs, err := endNudgeRunsTx(tx, id)
		if err != nil {
			return fmt.Errorf("store: end the nudge runs on %s: %w", id, err)
		}
		*ended = append(*ended, runs...)
	}
	return nil
}

// threadGroupMoveRefusal names why a named id matched nothing, inside the
// move's own transaction. It runs only on that path, so the extra read
// costs nothing on a move that landed.
func threadGroupMoveRefusal(tx *sql.Tx, threadID string) error {
	var exists bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM threads WHERE id = ?)`, threadID).Scan(&exists)
	switch {
	case err != nil:
		return fmt.Errorf("probe thread: %w", err)
	case !exists:
		return ErrThreadGone
	}
	return ErrThreadGroupGone
}
