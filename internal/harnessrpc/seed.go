// seed.go — HarnessSeed / HarnessReset: declarative
// database + workspace fixtures for the agent test harness.
//
// Seeding runs through production paths for projects, threads, and workflow
// items. Completed ordinary-thread history writes the rows the app would have
// persisted after the fact; workflow definitions/profile/item driving live in
// workflows.go and never write workflow persistence directly.
package harnessrpc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/harness"
	"agent-overflow/internal/store"

	"github.com/google/uuid"
)

// HarnessSeedSpec is the root fixture document.
type HarnessSeedSpec struct {
	// ProviderHome writes files under the harness-owned provider home
	// (<dataRoot>/home) before any project seeds: `.claude.json` MCP
	// config, `.claude/settings.json`, skills, or a pre-baked
	// `.claude/projects/...` transcript to pair with a thread's
	// SessionRef. Paths are slash-separated and relative to that home;
	// anything resolving outside it is refused.
	ProviderHome []HarnessSeedHomeFile `json:"providerHome,omitempty"`
	Projects     []HarnessSeedProject  `json:"projects,omitempty"`
}

// HarnessSeedHomeFile is one file written under the provider home.
type HarnessSeedHomeFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// HarnessSeedProject creates (or reuses) a workspace and its threads.
type HarnessSeedProject struct {
	// Name labels the generated workspace dir when Repo is used.
	Name string `json:"name"`
	// Path points at an existing directory to use as the project root.
	// Mutually exclusive with Repo.
	Path string `json:"path,omitempty"`
	// Repo builds a throwaway git repository under
	// <dataRoot>/workspaces/<Name>.
	Repo    *harness.RepoSpec   `json:"repo,omitempty"`
	Threads []HarnessSeedThread `json:"threads,omitempty"`
	// Workflows installs project-scoped definitions/profile data and starts
	// work items through WorkflowStartRun.
	Workflows *HarnessSeedWorkflows `json:"workflows,omitempty"`
}

// HarnessSeedThread creates one thread plus optional pre-baked history.
type HarnessSeedThread struct {
	Title string `json:"title,omitempty"`
	// Provider defaults to "claude"; Model to a provider-appropriate
	// default.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Mode defaults to "chat"; RuntimeMode to "approval-required".
	Mode        string `json:"mode,omitempty"`
	RuntimeMode string `json:"runtimeMode,omitempty"`
	// SessionRef pre-binds a provider session cursor (pair with a
	// seeded ~/.claude session file to exercise resume flows).
	SessionRef string `json:"sessionRef,omitempty"`
	Archived   bool   `json:"archived,omitempty"`
	// SpawnedBy is the title of a thread seeded earlier in this project.
	// The thread is recorded as that thread's thread_spawn, through a
	// finished spawn request row, owned by its spawner as a spawn with the
	// default placement leaves it, so the sidebar lists no row for it.
	SpawnedBy string `json:"spawnedBy,omitempty"`
	// SpawnedByID is the id of a thread seeded before, in any project: the
	// spawner of a thread an agent spawned into another project. At most
	// one of SpawnedBy and SpawnedByID.
	SpawnedByID string `json:"spawnedById,omitempty"`
	// Placement "standalone" gives a spawned thread a sidebar row, as a
	// spawn placed standalone leaves it. Empty keeps it owned.
	Placement string `json:"placement,omitempty"`
	// Assistant makes the thread an assistant's current thread, its title
	// the name, with the record and home New Assistant makes and no opening
	// message. The thread moves into the home, out of its project, and the
	// assistant serves that project.
	Assistant bool              `json:"assistant,omitempty"`
	Turns     []HarnessSeedTurn `json:"turns,omitempty"`
}

// HarnessSeedTurn is one completed exchange: the user message plus the
// assistant-side items that followed it.
type HarnessSeedTurn struct {
	UserText string `json:"userText"`
	// UserMeta is the user message's meta, such as the origin of a
	// message another agent wrote.
	UserMeta json.RawMessage   `json:"userMeta,omitempty"`
	Items    []HarnessSeedItem `json:"items,omitempty"`
	// Repeat seeds this turn that many times in a row (default 1), each
	// at its own turn index and minute. It is how a fixture describes a
	// thread of tens of thousands of items without shipping one row per
	// item: put the rows a test reads in their own single turns and the
	// bulk between them.
	Repeat int `json:"repeat,omitempty"`
	// Incomplete leaves the turn without completed_at — the state a
	// crash recovery or "still running" UI probe sees.
	Incomplete bool `json:"incomplete,omitempty"`
	// StopReason defaults to "end_turn" for completed turns.
	StopReason string `json:"stopReason,omitempty"`
}

// HarnessSeedItem is one timeline row. Kind uses the store's item kinds
// (assistant_text, thinking, tool_call, command, command_output, error,
// compaction). Unset fields get the same defaults the store applies.
type HarnessSeedItem struct {
	// ID names the row; empty mints one. A fixture sets it when another
	// row's meta must name this one (an abandonment record's `item_ids`)
	// or when the id itself is the contract (store.AbandonedBlocksRecordID).
	ID       string          `json:"id,omitempty"`
	Kind     string          `json:"kind"`
	Role     string          `json:"role,omitempty"`   // default "assistant"
	Status   string          `json:"status,omitempty"` // default "completed"
	Summary  string          `json:"summary"`
	ToolName string          `json:"toolName,omitempty"`
	Meta     json.RawMessage `json:"meta,omitempty"`
	// Posts is the row's items.posts (store.Item.Posts): 1 for a row of a
	// posts turn, 2 for a post. Nothing in a running app writes either
	// yet, so a fixture of a posts turn sets it here.
	Posts int `json:"posts,omitempty"`
	// Payload attaches heavy content loaded on demand (diff bodies,
	// command output, thinking text).
	Payload *HarnessSeedPayload `json:"payload,omitempty"`
	// Images are stored as attachments of the seeded thread, as an upload
	// stores them, and listed in the row's meta `attachments` in the shape
	// a generated image's row carries (triage generatedImageMetaForProvider).
	// The rest of Meta is kept; a Meta that already lists attachments is
	// refused.
	Images []HarnessSeedImage `json:"images,omitempty"`
}

// HarnessSeedImage is one image a seeded row carries.
type HarnessSeedImage struct {
	Filename string `json:"filename"`
	// Data is the image file, base64-encoded. Its type is read from the
	// bytes; bytes that are not an image are refused.
	Data string `json:"data"`
}

// HarnessSeedPayload is the heavy-content sidecar for an item.
type HarnessSeedPayload struct {
	Kind string `json:"kind"`
	Meta string `json:"meta,omitempty"`
	Data string `json:"data"`
	// PadBefore and PadAfter wrap Data in at least that many bytes of
	// generated filler lines, rounded up to a whole line, so a fixture can
	// describe a multi-megabyte tool output without shipping one over the
	// wire. Every filler line is seedPadLineBytes wide, so the offset Data
	// lands at is one a test can compute.
	PadBefore int `json:"padBefore,omitempty"`
	PadAfter  int `json:"padAfter,omitempty"`
}

// HarnessSeedResult reports what was created, in spec order.
type HarnessSeedResult struct {
	// HomeFiles lists the providerHome paths written, home-relative.
	HomeFiles []string                   `json:"homeFiles,omitempty"`
	Projects  []HarnessSeedProjectResult `json:"projects"`
}

// HarnessSeedProjectResult pairs created ids with their workspace path.
type HarnessSeedProjectResult struct {
	ProjectID   string   `json:"projectId"`
	Path        string   `json:"path"`
	ThreadIDs   []string `json:"threadIds"`
	WorkItemIDs []string `json:"workItemIds"`
}

// HarnessSeed decodes and applies a seed spec.
//
// It takes RAW JSON rather than a typed parameter so the decode is
// STRICT: `internal/harness/scenario`'s parser has always refused unknown
// fields, and until this the seed half of the same document format
// accepted them — so a caller's `treads: [...]` seeded nothing, returned
// success, and failed several assertions later as a missing thread. See
// app_harness_json.go. In-process callers use seed() with a typed spec.
//
// Harness methods are not in the generated TS bindings (the receiver is
// registered only by an isolated boot), so the wire shape is unchanged by
// this: the dispatcher hands any JSON object straight through.
func (h *Harness) HarnessSeed(raw json.RawMessage) (HarnessSeedResult, error) {
	var spec HarnessSeedSpec
	if err := decodeStrictJSON("seed spec", raw, &spec); err != nil {
		return HarnessSeedResult{}, err
	}
	return h.seed(spec)
}

// Seed is the typed in-process companion used by App integration tests. It is
// a free function so it cannot accidentally join the reflected RPC surface;
// wire callers use HarnessSeed and therefore retain strict JSON decoding.
func Seed(h *Harness, spec HarnessSeedSpec) (HarnessSeedResult, error) {
	if h == nil {
		return HarnessSeedResult{}, fmt.Errorf("harness receiver unavailable")
	}
	return h.seed(spec)
}

// seed applies the spec. Not transactional across projects: a
// mid-spec failure returns the error with earlier projects already
// created — HarnessReset is the recovery tool, and partial state plus a
// loud error beats a bespoke rollback engine inside a test harness.
func (h *Harness) seed(spec HarnessSeedSpec) (result HarnessSeedResult, err error) {
	// See Harness.mutate: a concurrent reset would RemoveAll the workspaces
	// tree this seed is writing repositories into.
	h.mutate.Lock()
	defer h.mutate.Unlock()
	if len(spec.Projects) == 0 && len(spec.ProviderHome) == 0 {
		return HarnessSeedResult{}, fmt.Errorf("seed spec has no projects and no providerHome files")
	}
	// Home files first: a thread with a SessionRef pairs with a transcript
	// under `<home>/.claude/projects`, and resume probes the file the
	// moment the thread's session starts.
	for fi, file := range spec.ProviderHome {
		written, err := h.seedHomeFile(file)
		if err != nil {
			return result, fmt.Errorf("seed providerHome file %d (%s): %w", fi+1, file.Path, err)
		}
		result.HomeFiles = append(result.HomeFiles, written)
	}
	workflowSeed := specHasWorkflowSeed(spec)
	if workflowSeed {
		if err := validateWorkflowSeedPlan(spec); err != nil {
			return HarnessSeedResult{}, err
		}
		if h.config.Host == nil {
			return HarnessSeedResult{}, fmt.Errorf("seed workflows: harness host unavailable")
		}
		if requireErr := h.config.Host.RequireWorkflowEngine(); requireErr != nil {
			return HarnessSeedResult{}, fmt.Errorf("seed workflows: %w", requireErr)
		}
	}
	for pi, project := range spec.Projects {
		created, err := h.seedProject(project)
		if err != nil {
			return result, fmt.Errorf("seed project %d (%s): %w", pi+1, project.Name, err)
		}
		result.Projects = append(result.Projects, created)
	}
	if workflowSeed {
		if err := h.seedWorkflowItemsForProjects(spec, &result); err != nil {
			return result, err
		}
	}
	return result, nil
}

// seedHomeFile writes one providerHome file under the harness-owned
// credential home. CredentialHome, not HomeDir: HomeDir is empty under
// AO_HARNESS_KEEP_HOME, while CredentialHome is always `<dataRoot>/home`
// — the home App.canonicalHome() resolves against — so a seeded fixture
// can never land in the developer's real `~/.claude`.
func (h *Harness) seedHomeFile(file HarnessSeedHomeFile) (string, error) {
	if h.config.CredentialHome == "" {
		return "", fmt.Errorf("no harness provider home configured")
	}
	rel := path.Clean(file.Path)
	// Backslashes and colons are refused even where the OS would accept
	// them as filename bytes: the spec is slash-separated portable paths,
	// and `C:\...` or `a\b` from a Windows-minded caller must fail the
	// same way on every platform rather than seed a literally-named file.
	if file.Path == "" || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, "../") || path.IsAbs(rel) ||
		strings.ContainsAny(rel, `\:`) {
		return "", fmt.Errorf("path must be relative to the provider home (slash-separated, no traversal)")
	}
	dest := filepath.Join(h.config.CredentialHome, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(dest, []byte(file.Content), 0o600); err != nil {
		return "", err
	}
	return rel, nil
}

func (h *Harness) seedProject(spec HarnessSeedProject) (HarnessSeedProjectResult, error) {
	if (spec.Path == "") == (spec.Repo == nil) {
		return HarnessSeedProjectResult{}, fmt.Errorf("set exactly one of path or repo")
	}
	path := spec.Path
	if spec.Repo != nil {
		if spec.Name == "" {
			return HarnessSeedProjectResult{}, fmt.Errorf("repo projects need a name (it becomes the workspace dir)")
		}
		// The name must stay a single component under <dataRoot>/workspaces:
		// a traversal like "../outside" would generate (and later reset-wipe)
		// a repo outside the harness-owned tree.
		if spec.Name != filepath.Base(spec.Name) || spec.Name == "." || spec.Name == ".." ||
			strings.ContainsAny(spec.Name, `/\`) {
			return HarnessSeedProjectResult{}, fmt.Errorf("project name %q must be a plain directory name (no path separators or traversal)", spec.Name)
		}
		path = filepath.Join(h.config.DataRoot, "workspaces", spec.Name)
		if err := harness.CreateRepo(path, *spec.Repo); err != nil {
			return HarnessSeedProjectResult{}, err
		}
	}

	database := h.store()
	if h.config.Host == nil || database == nil {
		return HarnessSeedProjectResult{}, fmt.Errorf("harness host or store unavailable")
	}
	projectRow, err := h.config.Host.CreateProject(path)
	if err != nil {
		return HarnessSeedProjectResult{}, fmt.Errorf("create project: %w", err)
	}
	// CreateProject returns the caller-built row; reload the persisted row so
	// migration/store-owned fields such as the project slug are available to
	// the production config-dir helper below.
	projectRow, err = database.GetProject(projectRow.ID)
	if err != nil {
		return HarnessSeedProjectResult{}, fmt.Errorf("reload project: %w", err)
	}
	out := HarnessSeedProjectResult{ProjectID: projectRow.ID, Path: projectRow.Path}

	seededByTitle := map[string]string{}
	for ti, threadSpec := range spec.Threads {
		spawner := threadSpec.SpawnedByID
		if threadSpec.SpawnedBy != "" && spawner != "" {
			return out, fmt.Errorf("thread %d: spawnedBy and spawnedById are exclusive", ti+1)
		}
		if spawner != "" {
			if _, err := database.GetThread(spawner); err != nil {
				return out, fmt.Errorf("thread %d: spawnedById %q: %w", ti+1, spawner, err)
			}
		}
		if threadSpec.Placement != "" && (threadSpec.Placement != store.PlacementStandalone || (spawner == "" && threadSpec.SpawnedBy == "")) {
			return out, fmt.Errorf("thread %d: placement %q: only a spawned thread may be placed, and only standalone", ti+1, threadSpec.Placement)
		}
		if threadSpec.SpawnedBy != "" {
			var ok bool
			if spawner, ok = seededByTitle[threadSpec.SpawnedBy]; !ok {
				return out, fmt.Errorf("thread %d: spawnedBy %q names no thread seeded earlier in this project", ti+1, threadSpec.SpawnedBy)
			}
		}
		threadID, err := h.seedThread(projectRow.ID, threadSpec, spawner)
		if err != nil {
			return out, fmt.Errorf("thread %d: %w", ti+1, err)
		}
		out.ThreadIDs = append(out.ThreadIDs, threadID)
		if threadSpec.Title != "" {
			seededByTitle[threadSpec.Title] = threadID
		}
	}
	if spec.Workflows != nil {
		if err := h.seedProjectWorkflowFiles(projectRow, *spec.Workflows); err != nil {
			return out, err
		}
	}
	return out, nil
}

// seedThread creates one thread; spawnerID, when set, is the seeded thread
// recorded as having spawned it.
func (h *Harness) seedThread(projectID string, spec HarnessSeedThread, spawnerID string) (string, error) {
	providerName := spec.Provider
	if providerName == "" {
		providerName = "claude"
	}
	model := spec.Model
	if model == "" {
		switch providerName {
		case "codex":
			model = "gpt-5.2-codex"
		case "agy":
			model = "gemini-4-neon"
		default:
			model = "claude-opus-4-7"
		}
	}
	mode := spec.Mode
	if mode == "" {
		mode = "chat"
	}
	runtimeMode := spec.RuntimeMode
	if runtimeMode == "" {
		runtimeMode = "approval-required"
	}

	thread, err := h.config.Host.CreateThread(ThreadOptions{
		ProjectID:   projectID,
		Title:       spec.Title,
		Provider:    providerName,
		Model:       model,
		Mode:        mode,
		RuntimeMode: runtimeMode,
	})
	if err != nil {
		return "", fmt.Errorf("create thread: %w", err)
	}

	if spec.SessionRef != "" {
		if _, err := h.store().UpdateSessionRef(thread.ID, spec.SessionRef); err != nil {
			return thread.ID, fmt.Errorf("set session ref: %w", err)
		}
	}
	if err := h.seedHistory(thread.ID, spec.Turns); err != nil {
		return thread.ID, err
	}
	if spawnerID != "" {
		// The record a real thread_spawn leaves once it has answered: a
		// finished local spawn request from the spawner naming this thread.
		now := h.config.Now().UnixMilli()
		if err := h.store().InsertThreadRequest(store.ThreadRequest{
			Token: uuid.NewString(), CallerThreadID: spawnerID, Kind: store.ThreadRequestSpawn,
			TargetThreadID: thread.ID, State: store.ThreadRequestFinished,
			Answer: []byte("seeded"), AnswerKind: store.ThreadAnswerFinal,
			SettledAt: now, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return thread.ID, fmt.Errorf("record spawner: %w", err)
		}
		// Owned, as a spawn with the default placement leaves it, unless
		// the spec places it standalone.
		placement := store.PlacementOwned
		if spec.Placement != "" {
			placement = spec.Placement
		}
		if _, err := h.store().SetThreadPlacement([]string{thread.ID}, placement); err != nil {
			return thread.ID, fmt.Errorf("own by spawner: %w", err)
		}
	}
	if spec.Assistant {
		if _, err := h.config.Host.MakeAssistant(thread.ID); err != nil {
			return thread.ID, fmt.Errorf("make assistant: %w", err)
		}
	}
	if spec.SessionRef != "" || len(spec.Turns) > 0 || spawnerID != "" || spec.Assistant {
		// CreateThread announced an item-less row (IsDraft=true) with no
		// spawner. The history, session cursor and spawn record above went
		// in behind the store, so a page that is already open would keep
		// the first row until reload.
		h.config.Host.BroadcastThreadRow(thread.ID)
	}
	if spec.Archived {
		if err := h.config.Host.ArchiveThread(thread.ID); err != nil {
			return thread.ID, fmt.Errorf("archive: %w", err)
		}
	}
	return thread.ID, nil
}

// seedHistory writes turns + items with naturally spaced timestamps:
// the transcript ends "now" and each turn is a minute apart, so
// relative times and sidebar ordering look like a real session.
//
// The whole history goes in as one Store.InsertThreadHistory batch. A
// fixture can be tens of thousands of rows (`repeat`), and a transaction
// per row is the entire cost of seeding one.
func (h *Harness) seedHistory(threadID string, turns []HarnessSeedTurn) error {
	if len(turns) == 0 {
		return nil
	}
	database := h.store()
	if database == nil {
		return fmt.Errorf("store unavailable")
	}
	total := 0
	for _, turn := range turns {
		total += turnRepeat(turn)
	}
	base := h.config.Now().Add(-time.Duration(total) * time.Minute).UnixMilli()
	batch := store.ThreadHistoryBatch{}
	turnIndex := 0
	for i, turn := range turns {
		for range turnRepeat(turn) {
			// Turn indexes are 0-based, exactly as sendMessageLocked
			// allocates them: the first turn of a live thread is 0
			// (LastTurnIndex on an empty thread, un-incremented because
			// there are no prior items). Seeding from 1 made every seeded
			// thread one index off from the same conversation produced
			// live, which silently put turn-0-specific behavior out of
			// reach of the whole e2e suite — the conversation rollback
			// branches on `anchor.TurnIndex == 0` to drop the provider
			// session reference instead of slicing its transcript, and no
			// seeded fixture could ever reach it.
			at := base + int64(turnIndex)*time.Minute.Milliseconds()
			if err := appendSeedTurn(&batch, threadID, turnIndex, at, turn, h.config.Host.ImportSeedAttachment); err != nil {
				return fmt.Errorf("turn %d (spec %d): %w", turnIndex, i+1, err)
			}
			turnIndex++
		}
	}
	return database.InsertThreadHistory(threadID, batch)
}

// turnRepeat is how many consecutive turns one turn spec seeds.
func turnRepeat(spec HarnessSeedTurn) int {
	if spec.Repeat > 1 {
		return spec.Repeat
	}
	return 1
}

// importSeedImage stores one seeded image as an attachment of the thread
// (Host.ImportSeedAttachment).
type importSeedImage func(threadID, filename string, data []byte, createdAt int64) (store.Attachment, error)

func appendSeedTurn(batch *store.ThreadHistoryBatch, threadID string, turnIndex int, at int64, spec HarnessSeedTurn, importImage importSeedImage) error {
	if spec.UserText == "" {
		return fmt.Errorf("userText must be non-empty")
	}
	turnID := fmt.Sprintf("%s:%d", threadID, turnIndex)
	batch.Turns = append(batch.Turns, store.Turn{
		TurnID:    turnID,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		StartedAt: at,
	})
	batch.Rows = append(batch.Rows, store.HistoryRow{Item: store.Item{
		ID:        seedID(),
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		ItemIndex: 0,
		Kind:      "user_text",
		Role:      "user",
		Summary:   spec.UserText,
		Meta:      string(spec.UserMeta),
		CreatedAt: at,
		UpdatedAt: at,
	}})

	for ii, itemSpec := range spec.Items {
		itemAt := at + int64(ii+1)*1000
		row, err := seedItemRow(threadID, turnIndex, ii+1, itemAt, itemSpec, importImage)
		if err != nil {
			return fmt.Errorf("item %d: %w", ii+1, err)
		}
		batch.Rows = append(batch.Rows, row)
	}

	if !spec.Incomplete {
		stopReason := spec.StopReason
		if stopReason == "" {
			stopReason = "end_turn"
		}
		batch.Completions = append(batch.Completions, store.TurnCompletion{
			TurnID:      turnID,
			CompletedAt: at + int64(len(spec.Items)+1)*1000,
			StopReason:  stopReason,
		})
	}
	return nil
}

// seedID mints an item or payload id. Time-ordered, so a large fixture
// appends to the id indexes instead of dirtying pages across all of them,
// which is most of what a bulk seed writes.
func seedID() string { return uuid.Must(uuid.NewV7()).String() }

func seedItemRow(threadID string, turnIndex, itemIndex int, at int64, spec HarnessSeedItem, importImage importSeedImage) (store.HistoryRow, error) {
	if spec.Kind == "" {
		return store.HistoryRow{}, fmt.Errorf("kind must be non-empty")
	}
	meta := string(spec.Meta)
	if len(spec.Images) > 0 {
		var err error
		if meta, err = seedImagesMeta(threadID, at, spec, importImage); err != nil {
			return store.HistoryRow{}, err
		}
	}
	role := spec.Role
	if role == "" {
		role = "assistant"
	}
	id := spec.ID
	if id == "" {
		id = seedID()
	}
	item := store.Item{
		ID:        id,
		ThreadID:  threadID,
		TurnIndex: turnIndex,
		ItemIndex: itemIndex,
		Kind:      spec.Kind,
		Role:      role,
		Status:    spec.Status,
		Summary:   spec.Summary,
		ToolName:  spec.ToolName,
		Meta:      meta,
		Posts:     spec.Posts,
		CreatedAt: at,
		UpdatedAt: at,
	}
	if spec.Payload == nil {
		return store.HistoryRow{Item: item}, nil
	}
	data, err := seedPayloadData(*spec.Payload)
	if err != nil {
		return store.HistoryRow{}, err
	}
	payload := store.Payload{
		ID:        seedID(),
		Kind:      spec.Payload.Kind,
		Meta:      spec.Payload.Meta,
		Data:      data,
		CreatedAt: at,
	}
	item.PayloadID = payload.ID
	return store.HistoryRow{Item: item, Payload: &payload}, nil
}

// seedImagesMeta stores spec's images as attachments of the thread and
// returns spec's meta with them listed under `attachments`.
func seedImagesMeta(threadID string, at int64, spec HarnessSeedItem, importImage importSeedImage) (string, error) {
	fields := map[string]json.RawMessage{}
	if len(spec.Meta) > 0 {
		if err := json.Unmarshal(spec.Meta, &fields); err != nil {
			return "", fmt.Errorf("meta must be a JSON object to carry images: %w", err)
		}
		// A JSON null decodes without error, to a nil map.
		if fields == nil {
			return "", fmt.Errorf("meta is null; a row that seeds images takes an object or no meta")
		}
	}
	if _, ok := fields["attachments"]; ok {
		return "", fmt.Errorf("meta lists attachments and the row seeds images; name them in one place")
	}
	listed := make([]map[string]any, 0, len(spec.Images))
	for i, image := range spec.Images {
		data, err := base64.StdEncoding.DecodeString(image.Data)
		if err != nil {
			return "", fmt.Errorf("image %d (%s): data is not base64: %w", i+1, image.Filename, err)
		}
		stored, err := importImage(threadID, image.Filename, data, at)
		if err != nil {
			return "", fmt.Errorf("image %d (%s): %w", i+1, image.Filename, err)
		}
		listed = append(listed, map[string]any{
			"id":       stored.ID,
			"threadId": stored.ThreadID,
			"filename": stored.Filename,
			"mimeType": stored.MimeType,
			"size":     stored.Size,
			"kind":     "image",
		})
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		return "", fmt.Errorf("encode attachments: %w", err)
	}
	fields["attachments"] = encoded
	merged, err := json.Marshal(fields)
	if err != nil {
		return "", fmt.Errorf("encode meta: %w", err)
	}
	return string(merged), nil
}

// seedPadLineLimit bounds one payload's generated filler. A fixture that
// asks for more than this has a bug, and the store write it would produce
// is large enough to be worth refusing loudly.
const seedPadLineLimit = 64 << 20

// seedPayloadData renders Data with its generated filler around it.
func seedPayloadData(spec HarnessSeedPayload) ([]byte, error) {
	if spec.PadBefore < 0 || spec.PadAfter < 0 {
		return nil, fmt.Errorf("payload padBefore/padAfter must not be negative")
	}
	if spec.PadBefore+spec.PadAfter > seedPadLineLimit {
		return nil, fmt.Errorf("payload padding %d exceeds the %d byte limit",
			spec.PadBefore+spec.PadAfter, seedPadLineLimit)
	}
	if spec.PadBefore == 0 && spec.PadAfter == 0 {
		return []byte(spec.Data), nil
	}
	out := make([]byte, 0, spec.PadBefore+len(spec.Data)+spec.PadAfter)
	out = appendSeedPad(out, "before", spec.PadBefore)
	out = append(out, spec.Data...)
	return appendSeedPad(out, "after", spec.PadAfter), nil
}

// seedPadLineBytes is the width of one filler line. Every line is the same
// width, whichever side it is on, so a fixture's own `data` sits at an
// offset its test can compute rather than search for.
const seedPadLineBytes = len("pad before 000001: generated filler line\n")

// appendSeedPad writes numbered filler lines until at least bytes of them
// exist. Each line names its side and its number so a read of any range
// inside the padding says where in the payload it landed.
func appendSeedPad(out []byte, side string, bytes int) []byte {
	target := len(out) + bytes
	for line := 1; len(out) < target; line++ {
		out = append(out, fmt.Sprintf("pad %-6s %06d: generated filler line\n", side, line)...)
	}
	return out
}

// HarnessReset returns the harness to a blank slate without a process
// restart: every provider session is stopped, in-flight turn rows and
// orphaned background launches are settled through the startup recovery
// paths, every
// project is deleted through the production cascade (which reaps
// checkpoints, drafts, attachments, and per-thread in-memory state),
// generated seed workspaces are removed so the same names re-seed
// cleanly, the app-wide "last used" chat profile that seeds a fresh
// draft's provider is cleared, provider usage readings and sign-ins are
// dropped, and harness-owned control state (scenario
// rules, an active replay, an in-flight recording, mock registrations)
// is dropped — the per-test isolation
// contract covers everything a previous test could have set, not just
// DB rows. Recorded bundles survive: they are captured artifacts, not
// test state. The caller reloads the page afterwards; DB-derived
// frontend state rebuilds from zero.
// stopPasses bounds how many times stopAllSessions stops the sessions the
// previous stops' work started. Each pass follows one hop of requests from
// a stopped thread back to the thread that asked; a chain longer than this
// is a defect, reported rather than waited out.
const stopPasses = 5

// stopAllSessions stops every thread's session, then the sessions that work
// those stops set off has started: a stop settles the requests other threads
// made of the stopped one, and each answer wakes its caller, which starts
// that caller's session again. stopFailed decides what one failed stop does;
// a non-nil return ends the stop.
func (h *Harness) stopAllSessions(threads []store.Thread, stopFailed func(threadID string, err error) error) error {
	ids := make([]string, 0, len(threads))
	for _, t := range threads {
		ids = append(ids, t.ID)
	}
	for pass := 0; len(ids) > 0; pass++ {
		if pass == stopPasses {
			return fmt.Errorf("sessions still starting after %d stop passes: %v", stopPasses, ids)
		}
		for _, threadID := range ids {
			if err := h.config.Host.StopSession(threadID); err != nil {
				if err := stopFailed(threadID, err); err != nil {
					return err
				}
			}
		}
		ids = h.config.Host.AwaitSessionEndWork()
	}
	return nil
}

func (h *Harness) HarnessReset() (err error) {
	// See Harness.mutate: two resets would both list the same projects and
	// double-cascade them, and a concurrent seed would leave a project row
	// pointing at a workspace this reset is about to delete.
	h.mutate.Lock()
	defer h.mutate.Unlock()
	// The merged pull request cleanup polls the forge and removes
	// worktrees from rows the cascade below deletes: a pass it began for
	// the previous test would read the forge after its log is cleared, or
	// act on a project being deleted. It resumes, from nothing, last.
	if h.config.Host != nil {
		defer h.config.Host.PauseMergedPRCleanup()()
	}
	// Harness-owned state first: a running replay emits events and an
	// in-flight recording holds a capture window — both must die before
	// the state they reference does. A perf run is the same shape one
	// layer out: it holds a sampler goroutine AND a set of armed in-page
	// meters, and the caller reloads the page after a reset, so nothing
	// would ever disarm them.
	h.stopPerfRunForReset()
	h.mu.Lock()
	replayer := h.replayer
	recording := h.recording
	h.recording = nil
	h.scenarioRules = nil
	h.mu.Unlock()
	h.forge.Reset()
	h.forgeAPIServer().setOffline(false)
	if err := h.resetTrackers(); err != nil {
		return err
	}
	if h.config.Host != nil {
		if usage := h.config.Host.ClaudeUsageFake(); usage != nil {
			usage.Clear("")
		}
	}
	if err := h.resetProviderUpdates(); err != nil {
		return err
	}
	if err := h.resetCodexResetCredits(); err != nil {
		return err
	}
	if replayer != nil {
		replayer.Stop()
	}
	if recording != nil && recording.dir != "" {
		if err := os.RemoveAll(recording.dir); err != nil {
			return fmt.Errorf("discard in-flight recording %q: %w", recording.Name, err)
		}
		log.Printf("harness: reset: discarded in-flight recording %q", recording.Name)
	}

	resumeEngine, err := h.prepareWorkflowReset()
	if err != nil {
		if resumeEngine != nil {
			err = errors.Join(err, resumeEngine())
		}
		return err
	}
	defer func() {
		if resumeEngine != nil {
			err = errors.Join(err, resumeEngine())
		}
	}()

	database := h.store()
	if h.config.Host == nil || database == nil {
		return fmt.Errorf("harness host or store unavailable")
	}
	threads, err := database.ListThreads()
	if err != nil {
		return fmt.Errorf("list threads: %w", err)
	}
	if err := h.stopAllSessions(threads, func(threadID string, err error) error {
		// Keep going: a half-dead session must not wedge the reset;
		// the delete cascade below is the authoritative cleanup.
		log.Printf("harness: reset: stop session %s: %v", threadID, err)
		return nil
	}); err != nil {
		return err
	}
	if err := h.config.Host.RecoverCrashedTurns(); err != nil {
		return fmt.Errorf("settle in-flight turns: %w", err)
	}
	// A command another computer started here is no project's or thread's,
	// so the cascade below keeps its receipt, its log and, while it runs,
	// its process. The next test must find none of them.
	if err := h.config.Host.ResetRemoteJobs(); err != nil {
		return fmt.Errorf("reset remote jobs: %w", err)
	}
	// StopSession made every persisted running background launch an orphan.
	// Production deletion correctly refuses those rows, so settle them through
	// the same idempotent path startup uses before applying the delete cascade.
	if err := h.config.Host.RecoverOrphanedBackgroundTasks(); err != nil {
		return fmt.Errorf("settle orphaned background tasks: %w", err)
	}
	// Mock registrations belong to the sessions just stopped; carrying
	// them across the reset would leak previous tests' (exited) mocks
	// into the next test's HarnessListMocks.
	h.mu.Lock()
	ctrl := h.control
	h.mu.Unlock()
	if ctrl != nil {
		ctrl.ClearMocks()
	}
	projects, err := database.ListProjectsWithThreadCounts()
	if err != nil {
		return fmt.Errorf("list projects: %w", err)
	}
	for _, p := range projects {
		// Production deletion cascades these rows too (D25), and cleans up the
		// run worktrees git still knows about. Reset owns disk cleanup wholesale
		// — it removes the generated workspace tree below — so it drops the rows
		// first and hands DeleteProject a project with nothing left to walk,
		// rather than spending a git subprocess per checkout on fixtures that are
		// about to be deleted outright.
		if err := database.DeleteProjectWorkflowRecords(p.Project.ID); err != nil {
			return fmt.Errorf("delete workflow records for project %s: %w", p.Project.ID, err)
		}
		if err := h.config.Host.DeleteProject(p.Project.ID); err != nil {
			return fmt.Errorf("delete project %s: %w", p.Project.ID, err)
		}
	}
	// Threads outside every project (an assistant's own, past and helper
	// threads, a terminal thread) are no project's, so the cascade above
	// leaves them. An assistant's delete takes its past threads, helpers
	// and home with it, so assistants go first and a thread already gone
	// is passed over.
	outside, err := database.ThreadIDsOutsideProjects()
	if err != nil {
		return err
	}
	for _, id := range outside {
		exists, err := database.ThreadExists(id)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := h.config.Host.DeleteThread(id); err != nil {
			return fmt.Errorf("delete thread %s: %w", id, err)
		}
	}
	// Persisted UI view state names entity ids — the workflows overlay
	// stack persists work-item ids — so left in place the next test's
	// fresh page restores a selection onto rows this reset just deleted
	// (observed as WorkflowGetItem store.ErrNotFound toasts). The caller
	// reloads the page after a reset, so a cleared scope rebuilds from
	// defaults.
	if err := h.config.Host.ClearUIState(); err != nil {
		return fmt.Errorf("clear persisted ui state: %w", err)
	}
	// The app-wide "last used" chat profile (chat_model_profiles) is the seed
	// a fresh "+ New" draft resolves its provider/model from when nothing else
	// pins them (seedChatModelProfile → LatestChatModelProfile). It is app-wide,
	// not project-scoped, so the project cascade above leaves it in place —
	// which let one test's codex thread set the default a later test's draft
	// then rendered against the wrong scenario. Reset owns per-test isolation,
	// so it clears it; the registry fallback is the blank-slate default.
	if err := database.ClearChatModelProfiles(); err != nil {
		return fmt.Errorf("clear chat model profiles: %w", err)
	}
	// A settled thread request receipt is detached from its thread when
	// the thread is deleted, not dropped with it, so the project cascade
	// above leaves one test's receipts for the next to find.
	if err := database.ClearThreadRequestReceipts(); err != nil {
		return fmt.Errorf("clear thread request receipts: %w", err)
	}
	// The session-import scan is a cached projection OF the rows just
	// deleted: its dedup subtracts sessions AO already has, so a scan taken
	// before this reset would keep hiding provider sessions whose threads no
	// longer exist for up to its TTL. Nothing else invalidates it (the
	// production reset is an import run finishing), so reset drops it here.
	h.config.Host.ResetSessionImporter()
	// What the forge adapters remember of a host or project (its schema,
	// merge settings, viewer, a failing read's backoff) belongs to the
	// fixture just cleared, which the next can contradict. The merged PR
	// cleanup is paused and the projects whose lists and pumps read the
	// forge are gone.
	h.config.Host.SetForgeHosts(nil)
	h.config.Host.ResetForgeCaches()
	// Usage readings are process-wide, not project-scoped: one spec's 5h
	// meter would otherwise draw in the next spec's composer. A sign-in a
	// spec left open would be rejoined by the next page that loads.
	h.config.Host.ResetProviderUsage()
	if err := h.config.Host.ResetProviderConnections(); err != nil {
		return fmt.Errorf("reset provider connections: %w", err)
	}
	h.config.Host.CancelProviderLogins()
	// A repository's fetch freshness and failure backoff are keyed by its
	// path, which the next fixture can reuse for another repository.
	h.config.Host.ForgetGitFetches()
	// One spec's wakes must not be readable by the next: HarnessPushSent
	// is a ledger with the same per-test lifetime as the mock registrations
	// above, and an unbounded one, so nothing else would ever drop it.
	h.config.Host.ForgetPushSent()
	// Retained events are the previous test's history. A fresh loopback
	// page replays notification:activated from zero by design (a click can
	// launch the window before its first connection), so an activation one
	// test sent would open its target, or toast its absence, on the next.
	h.config.Host.DropRetainedEvents()
	h.config.Host.DropReviewDiffImages()
	// Generated seed workspaces live under <dataRoot>/workspaces only —
	// removing the tree lets the next test seed the same project names
	// (CreateRepo refuses a surviving .git). User-supplied Path projects
	// are elsewhere and untouched.
	if err := os.RemoveAll(filepath.Join(h.config.DataRoot, "workspaces")); err != nil {
		return fmt.Errorf("remove generated workspaces: %w", err)
	}
	for _, dir := range []string{
		filepath.Join(h.config.DataDir, "projects"),
		filepath.Join(h.config.DataDir, "workflows"),
		filepath.Join(h.config.DataDir, "workflow-runs"),
	} {
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove workflow harness state %q: %w", dir, err)
		}
	}
	// The user and project memory scopes outlive every thread: left in
	// place, one test's facts would reach the next test's sessions, and a
	// project folder's .project-path would claim the key of a project the
	// next test seeds at the same path.
	if err := os.RemoveAll(filepath.Join(h.config.DataDir, "memory")); err != nil {
		return fmt.Errorf("remove the memory scopes: %w", err)
	}
	// Provider trees under the harness-owned home: seeded providerHome
	// fixtures AND the transcripts mock providers wrote during the test
	// (EnvTranscriptHome points here). Left in place they leak into the
	// next test's session-import scan and resume probes. CredentialHome is
	// always `<dataRoot>/home` — never the developer's real home, even
	// under AO_HARNESS_KEEP_HOME. The boot-written `.gitconfig` beside
	// these trees survives. The empty-path guard covers test fixtures
	// that build a Harness without a provider home.
	if h.config.CredentialHome != "" {
		for _, name := range []string{".claude", ".claude.json", ".codex", ".gemini"} {
			p := filepath.Join(h.config.CredentialHome, name)
			if err := os.RemoveAll(p); err != nil {
				return fmt.Errorf("remove provider home state %q: %w", p, err)
			}
		}
	}
	return nil
}
