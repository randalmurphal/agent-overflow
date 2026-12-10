package forgeapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
)

// The PR list's stored copy (store.PRListProject, one row per forge
// repository): what a subscribe answers before any forge read, and what
// the boot prefetch fills so the page opens on current rows. Every landed
// project read replaces its
// repository's row; a tick or the prefetch deletes the rows of
// repositories no project names. One writer owns the copy at a time
// (commitPRListStore): the latest started of the boot prefetch and the
// list pumps, a pump only while it runs, so a slower read of a writer
// that lost the copy never replaces a newer read or undoes a prune.

// storedPRLists reads every stored list, by repository key, with when
// each read's request started. A row that does not decode is skipped and logged: it
// is a cache the next read replaces.
func (s *Service) storedPRLists() (map[string]ProjectPRList, map[string]time.Time, error) {
	records, err := s.deps.Store().ListPRListProjects()
	if err != nil {
		return nil, nil, fmt.Errorf("read the stored lists: %w", err)
	}
	lists := make(map[string]ProjectPRList, len(records))
	readAt := make(map[string]time.Time, len(records))
	for key, record := range records {
		var list ProjectPRList
		if err := json.Unmarshal(record.ProjectJSON, &list); err != nil {
			log.Printf("pr list: the stored list of %s does not decode, ignoring it: %v", key, err)
			continue
		}
		lists[key] = list
		readAt[key] = time.UnixMilli(record.ReadAt)
	}
	return lists, readAt, nil
}

// storedPRListSnapshot assembles the snapshot of the current forge
// projects from the stored copy. It is Stale when a project's stored read
// is missing or older than the PR update interval. Seq and FetchedAt are
// the caller's.
func (s *Service) storedPRListSnapshot(ctx context.Context) (PRListSnapshot, error) {
	projects, projectsErr := s.projects(ctx)
	if err := ctx.Err(); err != nil {
		return PRListSnapshot{}, err
	}
	lists, readAt, err := s.storedPRLists()
	if err != nil {
		return PRListSnapshot{}, fmt.Errorf("pr list: %w", err)
	}
	snapshot := assemblePRListSnapshot(projects, projectsErr, lists)
	snapshot.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	interval := s.prUpdatePollInterval()
	for _, project := range snapshot.Projects {
		if project.Repo == (gitops.RepoReference{}) {
			continue
		}
		at, ok := readAt[project.Repo.Key()]
		if !ok || time.Since(at) >= interval {
			snapshot.Stale = true
		}
	}
	return snapshot, nil
}

// prListWriter is a writer of the stored copy: the generation it took
// when it started (Service.listGen) and, for a pump, the pump.
type prListWriter struct {
	gen  uint64
	pump *prListPump
}

// commitPRListStore runs write, a change to the stored copy, if w still
// owns the copy (its generation is the latest, and a pump still runs). It
// reports whether write ran; a superseded or stopped writer's change is
// dropped. The store lock holds the ownership check and the write
// together, so a writer that lost the copy after its check cannot land
// after the new owner's write.
func (s *Service) commitPRListStore(w prListWriter, write func() error) (bool, error) {
	if s.listStoreHook != nil {
		s.listStoreHook("enter")
	}
	s.listStore.Lock()
	defer s.listStore.Unlock()
	s.mu.Lock()
	owner := s.listGen == w.gen && (w.pump == nil || s.list == w.pump)
	s.mu.Unlock()
	if !owner {
		return false, nil
	}
	if s.listStoreHook != nil {
		s.listStoreHook("owned")
	}
	return true, write()
}

// storePRListRead stores one repository's landed read for writer w,
// and reports whether it was stored. A failure is logged: the copy is a
// cache the next read replaces, and the page shows the read either way.
func (s *Service) storePRListRead(w prListWriter, record store.PRListProject) bool {
	stored, err := s.commitPRListStore(w, func() error {
		return s.deps.Store().PutPRListProject(record)
	})
	if err != nil {
		log.Printf("pr list: store the read of %s: %v", record.RepoKey, err)
	}
	return stored && err == nil
}

// touchPRListReadAt refreshes a repository's stored read_at timestamp for
// writer w when its PR rows are semantically unchanged, returning whether a
// stored row existed to update (or whether w no longer owns the store).
func (s *Service) touchPRListReadAt(w prListWriter, repoKey string, readAt int64) (owned, updated bool) {
	var ok bool
	owned, err := s.commitPRListStore(w, func() error {
		var touchErr error
		ok, touchErr = s.deps.Store().TouchPRListProjectReadAt(repoKey, readAt)
		return touchErr
	})
	if err != nil {
		log.Printf("pr list: refresh read time of %s: %v", repoKey, err)
		return owned, false
	}
	return owned, ok
}

// prunePRListStore deletes, for writer w, the stored lists of
// repositories no project names (current).
func (s *Service) prunePRListStore(w prListWriter, current map[string]bool) {
	keep := make([]string, 0, len(current))
	for key := range current {
		keep = append(keep, key)
	}
	if _, err := s.commitPRListStore(w, func() error {
		_, err := s.deps.Store().DeletePRListProjectsExcept(keep)
		return err
	}); err != nil {
		log.Printf("pr list: prune the stored lists: %v", err)
	}
}

// StartPRListPrefetch reads every forge project once in the background
// once settled returns (the first client's reads settled), so the stored
// copy is current when the page opens and its subscribe answers fresh
// rather than stale (PrefetchPRList). Close joins it.
func (s *Service) StartPRListPrefetch(settled func(context.Context) error) {
	s.wg.Go(func() {
		ctx := s.deps.Context()
		if err := settled(ctx); err != nil {
			return
		}
		if _, err := s.PrefetchPRList(ctx); err != nil && ctx.Err() == nil {
			log.Printf("pr list: boot prefetch: %v", err)
		}
	})
}

// PrefetchPRList reads, with background admission, no pump and no
// subscriber, every forge repository whose stored read is missing or
// older than the PR update interval, stores each landed read and holds
// nothing after. It takes the stored copy from any writer before it and
// owns it until a list pump starts: it reads nothing when one runs, and
// drops what lands after one started. It reports how many repositories it
// stored.
func (s *Service) PrefetchPRList(ctx context.Context) (int, error) {
	// The prefetch takes its own generation: a pump that stopped before
	// it started loses the copy to it, and one that starts after takes it
	// back.
	s.mu.Lock()
	running := s.list != nil && !s.list.DeadLocked()
	var writer prListWriter
	if !running {
		s.listGen++
		writer.gen = s.listGen
	}
	s.mu.Unlock()
	if running {
		return 0, nil
	}
	projects, err := s.projects(ctx)
	if err != nil {
		return 0, fmt.Errorf("list forge projects: %w", err)
	}
	lists, readAt, err := s.storedPRLists()
	if err != nil {
		return 0, err
	}
	interval := s.prUpdatePollInterval()
	repos := map[string]gitops.RepoReference{}
	names := map[string]ForgeProject{}
	current := map[string]bool{}
	var order []string
	for _, project := range projects {
		repo := project.Repo
		if project.Error != "" {
			// Its stored rows stay beside the origin's failure; the
			// repository is not read until the origin reads.
			if repo, ok := storedRepoOf(lists, project.ProjectID); ok {
				current[repo.Key()] = true
			}
			continue
		}
		key := repo.Key()
		current[key] = true
		if _, seen := repos[key]; seen {
			continue
		}
		repos[key], names[key] = repo, project
		if at, ok := readAt[key]; !ok || time.Since(at) >= interval {
			order = append(order, key)
		}
	}
	s.prunePRListStore(writer, current)
	if len(order) == 0 {
		return 0, nil
	}

	results := make(chan prListRepoRead, len(order))
	round := gitops.WithPRListRound(ctx)
	joinReads := startBounded(len(order), PRListReadConcurrency, func(i int) {
		read := prListRepoRead{key: order[i], repo: repos[order[i]], started: time.Now()}
		read.rows, read.err = s.listProjectPRs(round, read.repo)
		results <- read
	})
	defer joinReads()
	stored := 0
	for range order {
		read := <-results
		var detailErr *gitops.PRListDetailError
		if ctx.Err() != nil {
			continue
		}
		if read.err != nil && !errors.As(read.err, &detailErr) {
			log.Printf("pr list: prefetch of %s failed: %v", read.key, read.err)
			continue
		}
		detail := ""
		if detailErr != nil {
			fail := s.newRepoForgeFailure(read.repo, read.err)
			detail = fail.wire
			log.Printf("pr list: prefetch detail of %s failed (id: %s): %v", read.key, fail.correlationID, read.err)
		}
		project := names[read.key]
		encoded, err := json.Marshal(PRListRead(project.ProjectID, project.Name, read.repo, read.rows, s.deps.RowTickets(read.key, project.ProjectID, read.rows), read.started, detail))
		if err != nil {
			log.Printf("pr list: encode the prefetch of %s: %v", read.key, err)
			continue
		}
		if s.storePRListRead(writer, store.PRListProject{RepoKey: read.key, ProjectJSON: encoded, ReadAt: read.started.UnixMilli()}) {
			stored++
		}
	}
	if err := ctx.Err(); err != nil {
		return stored, err
	}
	return stored, nil
}
