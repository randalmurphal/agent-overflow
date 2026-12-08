package store

// Migration v183 adds remote workflow placement.
//
// work_items is rebuilt, carrying every current column, check and index, to
// add two things SQLite cannot add in place: the `computer-unavailable`
// reason in the reason CHECK, and the `computer` column beside it.
// work_items.computer is the placement default a run inherited from the call
// edge that created it, frozen when the edge is made; empty is the run's own
// computer. No table references work_items and no trigger reads it.
//
// workflow_remote_dispatches is the initiating computer's record of one
// element sent to another computer. The row is written before anything is
// sent, so a lost reply or a restart reconciles by the dispatch ID instead
// of sending the work again. attempt and unit_try name the element attempt
// the dispatch serves now: a resume that continues an interrupted element
// rebinds the still-running dispatch to its new attempt; element_digest is
// what makes that safe: only the same work at the same input commit is
// continued, and delivery_digest names the feedback and guidance its prompt
// carried, so continuing it acknowledges only those. stop_owed and collect_owed are messages the destination is
// still owed; usage_recorded makes counting the destination's spend against
// the run happen once.
//
// workflow_remote_receipts is the destination's acceptance of one dispatch,
// keyed by the authenticated calling device so a dispatch ID can never
// address another computer's work. request_digest makes a different request
// under the same ID a refusal rather than a second execution. join_branches
// are the exact branch refs the receipt made, the only ones its cleanup
// deletes; feedback_rendered records that the element's prompt reached a
// provider, which settles the sender's feedback.
const workflowRemotePlacementV183SQL = `
CREATE TABLE work_items_v183 (
    id               TEXT    PRIMARY KEY,
    project_id       TEXT    NOT NULL,
    goal             TEXT    NOT NULL,
    workflow_id      TEXT    NOT NULL,
    workflow_scope   TEXT    NOT NULL CHECK(workflow_scope IN ('project','shared')),
    snapshot         TEXT    NOT NULL DEFAULT '' CHECK(snapshot = '' OR json_valid(snapshot)),
    state            TEXT    NOT NULL CHECK(state IN ('running','needs-human','done','failed','cancelled')),
    reason           TEXT    NOT NULL DEFAULT '' CHECK(reason IN ('','gate','question','stuck','stalled','budget-exhausted','retries-exhausted','provider-retries-exhausted','provider-usage-limited','computer-unavailable','loop-limit-exhausted','check-failed-genuine','agent-error','wiring-error','disposition','setup-failed','interrupted','taken-over','unit-failed','child-failed','paused','checkpoint')),
    seeds            TEXT    NOT NULL DEFAULT '' CHECK(seeds = '' OR json_valid(seeds)),
    step_mode        INTEGER NOT NULL DEFAULT 0 CHECK(step_mode IN (0,1)),
    soft_stop        INTEGER NOT NULL DEFAULT 0 CHECK(soft_stop IN (0,1)),
    wake_signature   TEXT    NOT NULL DEFAULT '',
    pending_guidance TEXT    NOT NULL DEFAULT '',
    auto_resume_at   INTEGER NOT NULL DEFAULT 0,
    worktree_path    TEXT    NOT NULL DEFAULT '',
    branch           TEXT    NOT NULL DEFAULT '',
    base_branch      TEXT    NOT NULL DEFAULT '',
    budget           TEXT    NOT NULL DEFAULT '' CHECK(budget = '' OR json_valid(budget)),
    source           TEXT    NOT NULL CHECK(source IN ('manual','agent','call')),
    source_ref       TEXT    NOT NULL DEFAULT '',
    triage_thread_id TEXT    NOT NULL DEFAULT '',
    origin_thread_id TEXT    NOT NULL DEFAULT '',
    disposition      TEXT    NOT NULL DEFAULT '' CHECK(disposition = '' OR json_valid(disposition)),
    digest           TEXT    NOT NULL DEFAULT '' CHECK(digest = '' OR json_valid(digest)),
    parent_item_id   TEXT    NOT NULL DEFAULT '',
    parent_phase_id  TEXT    NOT NULL DEFAULT '',
    parent_unit_id   TEXT    NOT NULL DEFAULT '',
    parent_attempt   INTEGER NOT NULL DEFAULT 0 CHECK(parent_attempt >= 0),
    call_depth       INTEGER NOT NULL DEFAULT 0 CHECK(call_depth >= 0),
    created_at       INTEGER NOT NULL,
    started_at       INTEGER NOT NULL DEFAULT 0,
    ended_at         INTEGER NOT NULL DEFAULT 0,
    reports_owed     INTEGER NOT NULL DEFAULT 0 CHECK(reports_owed >= 0),
    computer         TEXT    NOT NULL DEFAULT '',
    CHECK((parent_item_id = '') = (parent_phase_id = '')),
    CHECK((parent_item_id = '') = (parent_attempt = 0)),
    CHECK((parent_item_id = '') = (call_depth = 0)),
    CHECK(parent_item_id = '' OR origin_thread_id = ''),
    CHECK(parent_unit_id = '' OR parent_item_id <> '')
);

INSERT INTO work_items_v183 (
    id, project_id, goal, workflow_id, workflow_scope, snapshot, state, reason, seeds, step_mode,
    soft_stop, wake_signature, pending_guidance, auto_resume_at, worktree_path, branch, base_branch,
    budget, source, source_ref, triage_thread_id, origin_thread_id, disposition, digest,
    parent_item_id, parent_phase_id, parent_unit_id, parent_attempt, call_depth,
    created_at, started_at, ended_at, reports_owed
)
SELECT
    id, project_id, goal, workflow_id, workflow_scope, snapshot, state, reason, seeds, step_mode,
    soft_stop, wake_signature, pending_guidance, auto_resume_at, worktree_path, branch, base_branch,
    budget, source, source_ref, triage_thread_id, origin_thread_id, disposition, digest,
    parent_item_id, parent_phase_id, parent_unit_id, parent_attempt, call_depth,
    created_at, started_at, ended_at, reports_owed
FROM work_items;

DROP TABLE work_items;
ALTER TABLE work_items_v183 RENAME TO work_items;

CREATE UNIQUE INDEX idx_work_items_agent_source_ref
  ON work_items(source_ref)
  WHERE source = 'agent' AND source_ref <> '';
CREATE INDEX idx_work_items_holding ON work_items(origin_thread_id, created_at, id)
 WHERE origin_thread_id <> '' AND (state = 'running' OR reports_owed > 0);
CREATE INDEX idx_work_items_origin_thread
  ON work_items(origin_thread_id)
  WHERE origin_thread_id <> '';
CREATE INDEX idx_work_items_parent
  ON work_items(parent_item_id, parent_phase_id, parent_attempt)
  WHERE parent_item_id <> '';
CREATE INDEX idx_work_items_project_created
  ON work_items(project_id, created_at);
CREATE INDEX idx_work_items_project_state_created
  ON work_items(project_id, state, created_at);
CREATE INDEX idx_work_items_state_created
  ON work_items(state, created_at, id);
CREATE INDEX idx_work_items_triage_thread
  ON work_items(triage_thread_id)
  WHERE triage_thread_id <> '';

CREATE TABLE workflow_remote_dispatches (
    dispatch_id      TEXT    PRIMARY KEY,
    item_id          TEXT    NOT NULL,
    phase_id         TEXT    NOT NULL,
    attempt          INTEGER NOT NULL CHECK(attempt >= 1),
    unit_id          TEXT    NOT NULL DEFAULT '',
    unit_try         INTEGER NOT NULL DEFAULT 0 CHECK(unit_try >= 0),
    computer_id      TEXT    NOT NULL,
    state            TEXT    NOT NULL CHECK(state IN ('prepared','accepted','finished','settled','stopped','abandoned')),
    stop_owed        INTEGER NOT NULL DEFAULT 0 CHECK(stop_owed IN (0,1)),
    collect_owed     INTEGER NOT NULL DEFAULT 0 CHECK(collect_owed IN (0,1)),
    usage_recorded   INTEGER NOT NULL DEFAULT 0 CHECK(usage_recorded IN (0,1)),
    project_id       TEXT    NOT NULL DEFAULT '',
    provider         TEXT    NOT NULL DEFAULT '',
    input_commit     TEXT    NOT NULL DEFAULT '',
    element_digest   TEXT    NOT NULL DEFAULT '',
    delivery_digest  TEXT    NOT NULL DEFAULT '',
    output_commit    TEXT    NOT NULL DEFAULT '',
    remote_thread_id TEXT    NOT NULL DEFAULT '',
    outcome          TEXT    NOT NULL DEFAULT '' CHECK(outcome = '' OR json_valid(outcome)),
    detail           TEXT    NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL
);

CREATE INDEX idx_workflow_remote_dispatches_element
  ON workflow_remote_dispatches(item_id, phase_id, unit_id, created_at);

CREATE INDEX idx_workflow_remote_dispatches_live
  ON workflow_remote_dispatches(state)
  WHERE state IN ('prepared','accepted','finished') OR stop_owed = 1 OR collect_owed = 1;

CREATE TABLE workflow_remote_receipts (
    caller_device_id TEXT    NOT NULL,
    dispatch_id      TEXT    NOT NULL,
    request_digest   TEXT    NOT NULL,
    project_id       TEXT    NOT NULL,
    origin           TEXT    NOT NULL DEFAULT '' CHECK(origin = '' OR json_valid(origin)),
    input_commit     TEXT    NOT NULL,
    worktree_path    TEXT    NOT NULL DEFAULT '',
    branch           TEXT    NOT NULL DEFAULT '',
    join_branches    TEXT    NOT NULL DEFAULT '' CHECK(join_branches = '' OR json_valid(join_branches)),
    state            TEXT    NOT NULL CHECK(state IN ('accepted','running','finished','stopped')),
    stop_requested   INTEGER NOT NULL DEFAULT 0 CHECK(stop_requested IN (0,1)),
    thread_id        TEXT    NOT NULL DEFAULT '',
    feedback_rendered INTEGER NOT NULL DEFAULT 0 CHECK(feedback_rendered IN (0,1)),
    outcome          TEXT    NOT NULL DEFAULT '' CHECK(outcome = '' OR json_valid(outcome)),
    narrative        TEXT    NOT NULL DEFAULT '',
    output_commit    TEXT    NOT NULL DEFAULT '',
    artifacts        TEXT    NOT NULL DEFAULT '' CHECK(artifacts = '' OR json_valid(artifacts)),
    collected        INTEGER NOT NULL DEFAULT 0 CHECK(collected IN (0,1)),
    created_at       INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL,
    PRIMARY KEY(caller_device_id, dispatch_id)
);

CREATE INDEX idx_workflow_remote_receipts_active
  ON workflow_remote_receipts(state)
  WHERE state IN ('accepted','running');
`

const workflowRemotePlacementMigrationVersion = 183
