package forgeapp

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"sync"
	"time"

	"agent-overflow/internal/forgeapi"
	gitops "agent-overflow/internal/git"
	"agent-overflow/internal/store"
)

// One tick of the PR list pump (pr_list.go): each forge project's
// read (git.Core.ListProjectPRs: the forge's fixed request set, never one
// per row), once per repository with at most PRListReadConcurrency at a
// time. Each read is folded in, stored and published as it lands, in the
// pump goroutine, so frames go out in sequence order. Reads run outside
// Service.mu.

// PRListReadConcurrency bounds the project reads one tick runs at once.
// Each read is itself a few concurrent requests (3 to 7 on GitLab).
const PRListReadConcurrency = 4

// startBounded runs fn(0) to fn(n-1), at most limit at a time, on its own
// goroutine and returns the func that joins them, for a caller that
// consumes fn's results as they arrive.
func startBounded(n, limit int, fn func(int)) (join func()) {
	var wg sync.WaitGroup
	wg.Go(func() {
		sem := make(chan struct{}, limit)
		var members sync.WaitGroup
		for i := range n {
			sem <- struct{}{}
			members.Go(func() {
				defer func() { <-sem }()
				fn(i)
			})
		}
		members.Wait()
	})
	return wg.Wait
}

// prListProjectState is one repository's rows as last read: list is its
// repository-level ProjectPRList (rows, ReadAt, DetailError, and the
// project that named it), read whether it holds a read (landed or from the
// store). fail is the active failure (deduplicated like the PR pump's),
// graced a transient failure held back once while rows are on screen,
// detailFail the active detail failure.
type prListProjectState struct {
	list            ProjectPRList
	semanticEncoded []byte
	read            bool
	fail            prForgeFailure
	detailFail      prForgeFailure
	graced          bool
}

func (s *Service) listProjectPRs(ctx context.Context, repo gitops.RepoReference) ([]gitops.PRListRow, error) {
	if s.listFetchFn != nil {
		return s.listFetchFn(ctx, repo)
	}
	return s.git().ListProjectPRs(ctx, repo)
}

// lastForgeRepo is the repository a tick before read for projectID, from
// the projects it read (forge), carried forward while its origin fails.
func lastForgeRepo(forge []ForgeProject, projectID string) (gitops.RepoReference, bool) {
	for _, project := range forge {
		if project.ProjectID == projectID && project.Repo != (gitops.RepoReference{}) {
			return project.Repo, true
		}
	}
	return gitops.RepoReference{}, false
}

// storedRepoOf is the repository of the stored list projectID wrote, for
// a project whose origin cannot be read now.
func storedRepoOf(lists map[string]ProjectPRList, projectID string) (gitops.RepoReference, bool) {
	for _, list := range lists {
		if list.ProjectID == projectID && list.Repo != (gitops.RepoReference{}) {
			return list.Repo, true
		}
	}
	return gitops.RepoReference{}, false
}

// prListRepoRead is one repository's landed read; started is when its
// request started, the time its rows were observed at.
type prListRepoRead struct {
	key     string
	repo    gitops.RepoReference
	started time.Time
	rows    []gitops.PRListRow
	err     error
}

// pollPRList runs one tick under ctx (interactive for a subscribe or a
// refresh). It reports whether a project is failing (the retry schedule)
// and the earliest rate limit release among held projects.
func (s *Service) pollPRList(ctx context.Context, pump *prListPump) (bool, time.Time) {
	projects, projectsErr := s.projects(ctx)
	if ctx.Err() != nil {
		return false, time.Time{}
	}
	interactive := forgeapi.IsInteractive(ctx)
	s.mu.Lock()
	seeded := pump.seeded
	s.mu.Unlock()
	var stored map[string]ProjectPRList
	if !seeded {
		var err error
		if stored, _, err = s.storedPRLists(); err != nil {
			log.Printf("pr list: %v", err)
		}
	}

	// One read per repository, whatever number of projects (clones) name
	// it; a background read waits out its project's rate limit.
	repos := map[string]gitops.RepoReference{}
	var order []string
	current := map[string]bool{}
	projects = slices.Clone(projects)
	s.mu.Lock()
	if pump.DeadLocked() {
		s.mu.Unlock()
		return false, time.Time{}
	}
	if !pump.seeded {
		pump.seeded = true
		for key, list := range stored {
			semantic := list
			semantic.ReadAt = ""
			semJSON, _ := json.Marshal(semantic)
			pump.projects[key] = &prListProjectState{list: list, semanticEncoded: semJSON, read: true}
		}
	}
	for i, project := range projects {
		if project.Error != "" {
			// An origin this tick could not read keeps the repository read
			// for the project before, and so its rows, beside the error; it
			// is not read again until the origin reads.
			repo, ok := lastForgeRepo(pump.forge, project.ProjectID)
			if !ok {
				repo, ok = storedRepoOf(pump.listsLocked(), project.ProjectID)
			}
			if ok {
				projects[i].Repo = repo
				current[repo.Key()] = true
			}
			continue
		}
		key := project.Repo.Key()
		current[key] = true
		if _, seen := repos[key]; seen {
			continue
		}
		if state := pump.projects[key]; state != nil && !interactive && time.Now().Before(state.fail.release) {
			continue
		}
		repos[key] = project.Repo
		order = append(order, key)
	}
	pump.forge, pump.forgeErr = projects, projectsErr
	if projectsErr == nil {
		// A project removed, or whose origin moved, takes its rows along.
		for key := range pump.projects {
			if !current[key] {
				delete(pump.projects, key)
			}
		}
	}
	s.mu.Unlock()
	if projectsErr == nil {
		s.prunePRListStore(prListWriter{gen: pump.gen, pump: pump}, current)
	}

	results := make(chan prListRepoRead, len(order))
	round := gitops.WithPRListRound(ctx)
	joinReads := startBounded(len(order), PRListReadConcurrency, func(i int) {
		read := prListRepoRead{key: order[i], repo: repos[order[i]], started: time.Now()}
		read.rows, read.err = s.listProjectPRs(round, read.repo)
		results <- read
	})
	defer joinReads()
	for i := 0; i < len(order); {
		read := <-results
		i++
		if ctx.Err() != nil {
			continue
		}
		changed := s.landPRListRead(pump, read)
		// Drain any other repository reads already buffered in results before
		// publishing, avoiding O(N^2) snapshot marshals when repos finish together.
	drain:
		for i < len(order) {
			select {
			case next := <-results:
				i++
				if ctx.Err() == nil && s.landPRListRead(pump, next) {
					changed = true
				}
			default:
				break drain
			}
		}
		if changed {
			s.publishPRList(pump)
		}
	}
	if ctx.Err() != nil {
		return false, time.Time{}
	}
	s.mu.Lock()
	pump.landed = true
	s.mu.Unlock()
	_, failing, release := s.publishPRList(pump)
	return failing, release
}

// landPRListRead folds one repository's read into the pump, stores a
// successful one at the time its request started (refreshing SQLite
// read_at even when semantically unchanged), and reports whether the
// published pump state changed.
func (s *Service) landPRListRead(pump *prListPump, read prListRepoRead) bool {
	var detailErr *gitops.PRListDetailError
	listed := read.err == nil || errors.As(read.err, &detailErr)
	var tickets [][]store.KeyedTicket
	if listed {
		s.mu.Lock()
		projectID, _ := pump.projectNamingLocked(read.repo)
		s.mu.Unlock()
		tickets = s.deps.RowTickets(read.key, projectID, read.rows)
	}
	s.mu.Lock()
	if pump.DeadLocked() {
		s.mu.Unlock()
		return false
	}
	state := pump.projects[read.key]
	if state == nil {
		state = &prListProjectState{}
		pump.projects[read.key] = state
	}
	var record []byte
	var fallbackList *ProjectPRList
	readAt := read.started
	changed := false
	touchReadAt := false
	switch {
	case listed:
		if detailErr == nil {
			state.detailFail = prForgeFailure{}
		} else if fail := s.newRepoForgeFailure(read.repo, read.err); state.detailFail.key != fail.key {
			state.detailFail = fail
			log.Printf("pr list: detail of %s failed (id: %s): %v", read.key, fail.correlationID, read.err)
		}
		projectID, name := pump.projectNamingLocked(read.repo)
		nextList := PRListRead(projectID, name, read.repo, read.rows, tickets, readAt, state.detailFail.wire)
		semantic := nextList
		semantic.ReadAt = ""
		semanticJSON, semErr := json.Marshal(semantic)
		wasFailing := state.fail.failing() || state.graced
		semanticChanged := !state.read || wasFailing || semErr != nil || string(semanticJSON) != string(state.semanticEncoded)
		state.read, state.fail, state.graced = true, prForgeFailure{}, false
		if semanticChanged {
			state.list = nextList
			if semErr == nil {
				state.semanticEncoded = semanticJSON
			}
			changed = true
			encoded, err := json.Marshal(state.list)
			if err != nil {
				log.Printf("pr list: encode the read of %s: %v", read.key, err)
			} else {
				record = encoded
			}
		} else {
			touchReadAt = true
			if state.list.ReadAt == "" {
				state.list.ReadAt = nextList.ReadAt
			}
			copyList := state.list
			fallbackList = &copyList
		}
	default:
		fail := s.newRepoForgeFailure(read.repo, read.err)
		switch {
		case fail.kind == FailureTransient && state.read && !state.fail.failing() && !state.graced:
			state.graced = true
			log.Printf("pr list: read of %s failed (id: %s), retrying before reporting it: %v", read.key, fail.correlationID, read.err)
		case state.fail.key != fail.key:
			state.graced = false
			state.fail = fail
			changed = true
			log.Printf("pr list: read of %s failed (id: %s): %v", read.key, fail.correlationID, read.err)
		default:
			state.graced = false
		}
	}
	s.mu.Unlock()
	writer := prListWriter{gen: pump.gen, pump: pump}
	if record != nil {
		s.storePRListRead(writer, store.PRListProject{RepoKey: read.key, ProjectJSON: record, ReadAt: readAt.UnixMilli()})
	} else if touchReadAt {
		if owned, updated := s.touchPRListReadAt(writer, read.key, readAt.UnixMilli()); owned && !updated && fallbackList != nil {
			if encoded, err := json.Marshal(*fallbackList); err == nil {
				s.storePRListRead(writer, store.PRListProject{RepoKey: read.key, ProjectJSON: encoded, ReadAt: readAt.UnixMilli()})
			}
		}
	}
	return changed
}

// PRListRead is a repository's landed read as the list publishes and
// stores it: each row with its attention, sorted.
// tickets holds each row's tickets (prRowTickets), nil for none.
func PRListRead(projectID, name string, repo gitops.RepoReference, rows []gitops.PRListRow, tickets [][]store.KeyedTicket, readAt time.Time, detailError string) ProjectPRList {
	list := ProjectPRList{
		ProjectID: projectID, Name: name, Repo: repo, Rows: make([]PRListItem, 0, len(rows)),
		ReadAt: readAt.UTC().Format(time.RFC3339), DetailError: detailError,
	}
	for i, row := range rows {
		item := prListItemOf(row)
		if i < len(tickets) {
			item.Tickets = tickets[i]
		}
		list.Rows = append(list.Rows, item)
	}
	sortPRListItems(list.Rows)
	return list
}

// projectNamingLocked is the first project of the tick that names repo.
func (p *prListPump) projectNamingLocked(repo gitops.RepoReference) (string, string) {
	for _, project := range p.forge {
		if project.Repo == repo {
			return project.ProjectID, project.Name
		}
	}
	return "", ""
}

// listsLocked is each repository's list with its failure, by key.
func (p *prListPump) listsLocked() map[string]ProjectPRList {
	lists := make(map[string]ProjectPRList, len(p.projects))
	for key, state := range p.projects {
		list := state.list
		if list.Repo == (gitops.RepoReference{}) {
			list.Rows = []PRListItem{}
		}
		list.Error, list.ErrorKind, list.Reserve, list.ResumeAt = state.fail.wire, state.fail.kind, state.fail.reserve, state.fail.resumeAt
		list.ErrorDetails = state.fail.detail
		lists[key] = list
	}
	return lists
}

// publishPRList builds the snapshot from the pump's state and, when it
// differs from the last one, stamps, keeps and emits it. It reports the
// snapshot, whether a project is failing and the earliest rate limit
// release, for the retry schedule.
func (s *Service) publishPRList(pump *prListPump) (PRListSnapshot, bool, time.Time) {
	s.mu.Lock()
	if pump.DeadLocked() {
		s.mu.Unlock()
		return PRListSnapshot{}, false, time.Time{}
	}
	failing := false
	var release time.Time
	for _, state := range pump.projects {
		if state.fail.failing() || state.graced {
			failing = failing || !state.fail.rateLimited()
			if state.fail.rateLimited() && (release.IsZero() || state.fail.release.Before(release)) {
				release = state.fail.release
			}
		}
	}
	snapshot := assemblePRListSnapshot(pump.forge, pump.forgeErr, pump.listsLocked())
	snapshot.Stale = !pump.landed
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		s.mu.Unlock()
		log.Printf("pr list: encode the snapshot: %v", err)
		return snapshot, failing, release
	}
	if string(encoded) == string(pump.encoded) {
		snapshot = pump.snapshot
		s.mu.Unlock()
		return snapshot, failing, release
	}
	pump.encoded = encoded
	pump.seq = s.nextPRUpdateSeqLocked()
	snapshot.Seq = pump.seq
	snapshot.FetchedAt = time.Now().UTC().Format(time.RFC3339)
	pump.snapshot = snapshot
	s.mu.Unlock()
	s.emitPumpEvent(&pump.pumpCore, snapshot)
	return snapshot, failing, release
}

// assemblePRListSnapshot is the snapshot of projects from each
// repository's list (lists, by key): every project in the projects'
// order with its repository's rows and the projects' own read failure as
// Error. A project whose origin
// could not be read shows that failure beside the rows its repository
// had, found by its Repo or, without one, the list it last wrote.
func assemblePRListSnapshot(projects []ForgeProject, projectsErr error, lists map[string]ProjectPRList) PRListSnapshot {
	snapshot := PRListSnapshot{Projects: make([]ProjectPRList, 0, len(projects))}
	if projectsErr != nil {
		snapshot.Error = "The projects could not be read: " + projectsErr.Error()
	}
	for _, project := range projects {
		repo := project.Repo
		if repo == (gitops.RepoReference{}) {
			repo, _ = storedRepoOf(lists, project.ProjectID)
		}
		list, ok := ProjectPRList{}, false
		if repo != (gitops.RepoReference{}) {
			list, ok = lists[repo.Key()]
		}
		if !ok {
			list = ProjectPRList{Repo: repo}
		}
		list.ProjectID, list.Name = project.ProjectID, project.Name
		if list.Rows == nil {
			list.Rows = []PRListItem{}
		}
		if project.Error != "" {
			// The origin's failure, beside the rows read before it.
			list.Error, list.ErrorKind, list.ErrorDetails, list.Reserve, list.ResumeAt = project.Error, FailureForge, nil, false, ""
		}
		snapshot.Projects = append(snapshot.Projects, list)
	}
	return snapshot
}
