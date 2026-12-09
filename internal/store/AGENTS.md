# `internal/store`

This package owns SQLite schema, migrations, and typed persistence accessors. It
uses `modernc.org/sqlite`, WAL mode, one writer connection, and a small
`query_only` read pool.

Start with:

- [`docs/architecture/schema.md`](../../docs/architecture/schema.md) for table
  ownership and the boundary between replaceable history and authoritative
  state.
- [`docs/architecture/sqlite-store.md`](../../docs/architecture/sqlite-store.md)
  for connections, migrations, restore, triggers, and query rules.
- [`docs/architecture/thread-replica-sync.md`](../../docs/architecture/thread-replica-sync.md)
  before changing `history_rev`, `history_epoch`, or `SyncThreadWindow`.
- [`docs/architecture/data-flow.md`](../../docs/architecture/data-flow.md) for
  persistence timing and heavy-payload loading.

## Responsibility boundary

Store provider history as a cache. Provider session files remain authoritative
for conversation recovery. Derived render data such as highlight spans and
provider cost estimates is also cache content and may be discarded when stale.

Some SQLite rows are authoritative because no provider history can reconstruct
them. This includes account and credential records, personal membership,
accepted messages awaiting dispatch, transfer ownership and recovery state,
remote command acceptance, remote completion notification ownership, and
agent thread requests with the receipts that answer them and the owner
operations owed for them, and the user's time draft. Never
apply generic history retention or cleanup logic to these tables. Snapshot
restore must handle each authoritative family deliberately rather than treating
it as disposable provider history.

Persist data and constraints here. Keep provider lifecycle state in the provider
packages, workflow scheduling and transitions in `internal/workflow`, identity
policy and credential operations in `internal/identity`, transient presentation
state in the frontend, and logs in `internal/logging`. Store accessors may make
an atomic persistence decision; they must not become a business-logic layer.

## Schema and migrations

- `schema_v1.go` is the squashed baseline. `migrate.go` and
  `migration_v*.go` are the forward-only chain. An unshipped migration may be
  amended in a change that deliberately updates its hash in
  `migrate_freeze_test.go`; a shipped migration never is.
  Add a migration and a test; record each new version in `migrate_freeze_test.go`,
  and regenerate `schema_head.sql`, which a new database is created from
  ([migration model](../../docs/architecture/sqlite-store.md#migration-model)).
- A one-time data fix is a migration. Work too long to run at open goes in
  the migration's `Deferred` phase: idempotent, paced, progress in the data.
  A failing item is skipped for the run, recorded, and retried by the next
  open; the watermark does not pass it. Never fix a one-time state from a
  sweep, timer or standing job
  ([deferred phases](../../docs/architecture/sqlite-store.md#deferred-phases)).
  A fix applies to every copy of the data, what pointer forks show and
  holders keep included, through `fixShownHistoryTx`
  ([ownership](../../docs/architecture/sqlite-store.md#ownership)).
- New rebuild migrations contain their final SQL directly. The old
  `mustReplaceOnce`, `mustReplaceEvery`, and `mustCutFrom` derivations are
  frozen compatibility code, not a pattern for new migrations.
- A table rebuild must preserve every current column, index, trigger, and child
  relationship. Rebuilds run with foreign keys disabled on the dedicated writer
  connection; restore enforcement before that connection is reused.
- Add typed accessors with a new table. Update
  [`schema.md`](../../docs/architecture/schema.md) for every table and for
  indexes or triggers whose purpose is not evident from their declaration.
- Keep enum constraints and their Go validators aligned. The runtime-mode and
  reasoning-effort sets intentionally remain provider-free production code;
  cross-package tests pin them to `internal/provider`.
- A schema change lands with its upgrade-corpus entry: a new table, column
  or enumerated value is written by the top-up or declared in
  `e2e/tests/upgrade-corpus-config.ts`, and a migration that rewrites,
  moves or drops old rows is declared there as a `migrationExceptions`
  entry. The `upgrade-corpus-coverage` spec and the release upgrade check
  fail naming the entry
  ([release upgrade check](../../docs/architecture/release-upgrade-check.md)).

## Transactions and writes

- Keep operations atomic at the ownership boundary. History clone, import,
  placement, identity revocation, transfer state, and queue handoff all require
  one transaction when partial success would create an invalid state.
- Use `sqlExecutor` and `sqlQueryer` for helpers that must work on a pool or a
  caller transaction. Reads of connection-local state stay on `s.db`.
- A grouped write (`groupWriteItems`, `groupTx`) may share its transaction
  and commit with other writes, its own thread's included (`groupCommit`).
  Leave no transaction state: no PRAGMA, temp objects or shown-row split
  (`splitShownRowsTx` refuses one). A write whose cost has no bound takes
  its own transaction
  ([Connections](../../docs/architecture/sqlite-store.md#connections)).
- Return whether a row actually changed when callers emit update events.
  SQLite rows-affected proves that a row matched, not that its value changed.
  Put a null-safe `IS NOT` change predicate in the update and distinguish a
  no-op from a missing row.
- Read back changed rows inside the write transaction. Use the shared row-write
  helpers for single thread and project rows; write equivalent explicit logic
  for multi-row operations.
- Keep narrow state out of broad projections and whole-row updates. Columns
  such as import provenance, live todo, group membership, and worktree setup
  state have dedicated writers so a stale struct cannot overwrite them.
- Payload identity is `(thread_id, id)`. Turn identity is thread-scoped. Every
  accessor and join must carry the full identity.

## History and trigger contracts

- Item triggers maintain history stamps, the thread row's turn-error
  aggregate, payload garbage collection, imported history integrity,
  background-launch settlement, and the settlement of the review-comment
  claims of a message its user row delivers (a direct send or steer). A
  queued message's row can land before the provider has it: its claims
  settle in the confirmation's placement write
  (`settleDiffReviewClaimsTx`), and `RetireUndeliveredUserRow` returns
  them with the row of a message the provider never consumed. Do not
  duplicate or bypass those invariants in Go. The item triggers do no
  subagent card work: the cards are kept in Go (`subagent_card.go`).
- A write to a payload or plan row an item renders calls
  `bumpHistoryRevForItemTx` / `bumpHistoryRevForPayloadTx` so the owning row's
  `rev` moves with the thread stamp; plain `bumpHistoryRevTx` is only for a
  window-visible write with no owning item row. `UpdatePayloadSpans` bumps the
  thread that holds the payload, not the forks that show it or the row's
  `rev`: spans are a client-version-checked cache. An item-coupled write
  relies on the item trigger and must not double-bump.
- `SyncThreadWindow` reads store identity, stamps, and rows in one read
  transaction so they describe one WAL snapshot.
- `history_bulk_load` may suppress stamp triggers only in a transaction that
  writes the exact aggregate revision before commit and recomputes the
  subagent cards of every subtree it changed (`subagent_aggregate_stamps.go`).
  An item it inserts must be one a read already showed, or the thread must be
  rebuilt in the same transaction: under the flag the insert trigger stamps
  only the new row.
- Subagent cards live in `subagent_aggregates`, one row per anchor keyed
  `(thread_id, item_id)`; a local item read merges a clean row's public keys
  into the served meta, and stored meta never holds them: a writer that
  writes a row back reads it with `GetThreadItemForWrite`. A read walks the
  anchors no clean row keeps (`decorateSubagentAnchors`). A pointer fork
  reads an inherited anchor from the clean stamp of the lineage level that
  holds it when every row the stamp counts sits below the fork's cut there
  and no marker in `thread_fork_walked`, at the fork or a level it reads,
  names the anchor; an unmarked unstamped one that no level's row names as
  parent has no card; any other is walked (`inheritedStampReads`). A writer
  that makes a thread show other rows under an anchor than the level
  holding it counts records the anchor (`fork_walked.go`). A carrier stored
  after the imported resume prompt that names it is never stamped
  (`subagentPromptNamesSQL` reads local prompts) and is served by the walk.
  A visible row
  with a parent is written with its parent's card (`OpenSubagentCard`,
  `Item.SubagentCard`, `ItemPartialUpdate.SubagentCard`), and a counted
  preview-kind row changes its summary only with it; outside a bulk writer
  either write fails with `ErrSubagentAnchor`. The store feeds the card from
  the committed row in memory and writes it to the stamps at a flush
  (`FlushSubagentCards`, the card's `Close`, `Store.Close`). A write the card
  rules do not follow recomputes the chains it changed in its own
  transaction. Every bulk writer (import, pointer-fork copy and move to a
  holder, fork creation) writes without cards: it never copies
  `subagent_aggregates` rows or card keys between threads, and before it
  commits it recomputes every local anchor whose subtree it changed, through
  `bulkItemWrites` or with `restampSubagentAggregatesTx` for a thread it
  rebuilt. A holder keeps the clean stamps that move with its rows and
  drops the rest (`dropUnservedHolderStampsTx`); no recompute, recovery or
  restamp writes a holder's stamps (`subagentStampsFrozen`). A pointer-fork
  writer that changes which rows a fork reads (revert, hide) recomputes the
  fork's stamped copies. A stamp write
  follows a `threads.history_rev` advance in its transaction (the item
  write's trigger, or the writer's own bump), so the anchor and its
  completion siblings are served at a new revision. After a crash,
  `RecoverSubagentCards` recomputes the anchors of the agents that were
  running. A write with a card no running agent covers
  (`subagentCardLiveSQL`) flushes what that card reaches, and a write that
  stops agents flushes what their cards reach and what no open card
  reaches, in its own transaction (`cardWrite.settle`), so no row the boot
  pass would not recover waits for a flush. Flushes are chain-scoped: the
  cards of agents a write did not stop keep their accumulators for their
  own flush (`FlushSubagentChain`, `SubagentCard.Close`). A write that can
  stop an agent holds the lock of the thread's cards (`writeItems`,
  `groupWriteItems`, `bulkWriteItems`); a bulk writer without
  it (`bulkItemWrites`) fails if it stops one while the thread's cards
  hold anything, and the boot sweeps over every thread flush every card
  first (`sweepItemWrites`). The lock of a thread's cards is taken before
  the writer connection: no caller holds the writer connection when it
  opens, writes with, flushes or closes a card.
- A pointer fork reads its ancestors' rows in place, and a row, payload,
  append chunk or turn row a fork shows is immutable: the fork triggers
  refuse the write (`shownHistoryImmutable`). A writer that changes a row
  forks show gives them a copy first (`requireMutableItemTx`,
  `requireMutablePayloadTx`, `requireMutableTurnTx`), a writer that must
  remove rows forks show moves them to a holder first (`splitShownRowsTx`),
  and the delete of a thread forks read keeps it as a holder
  (`retireToHolderTx`)
  ([ownership](../../docs/architecture/sqlite-store.md#ownership)). Fix a
  refused write at its writer, never by narrowing a guard. A write that
  removes `thread_fork_lineage` rows calls `holdersMayBeReleased` after its
  commit, so the app deletes the holders it released.
- A delete claim (`threads.delete_claim`) fences its thread at every write
  that runs, moves or changes it (`checkThreadNotDeleting`); an app
  message's queue write passes it (`CheckThreadDeliverable`), and due reads
  ignore it. Claim, release
  and commit each change one delete's family in one transaction, and a
  worker's claim takes its owner, or the link a paired computer's owner
  reaches it by, as its fence (`workerFence`); keep that fence a parameter,
  not a read of this computer's state. The commit owes the paired computers
  its threads spawned on in the same transaction (`thread_owner_ops.go`).
- `threads.archived` has one writer, `setThreadArchivedTx`
  (`thread_archive.go`): an unarchive withdraws what the archive owed, in
  the flip's transaction. A new path
  that archives or reopens a thread calls it with its fence.
- A paired computer's call about its spawn is authenticated by one reader,
  `ReachSpawnLink` (`spawn_links.go`): the receipt for the token, device
  and source thread, lineage included, which records the owner's contact
  with a standing link. Do not add another device and source check. A
  receipt names its thread only while it is open (`openReceiptSQL`), for
  every naming write.
- Logical timeline reads include mutable and imported history. Ordered, limited,
  or recursive reads use `timelineArms` or `timelineIDSelection`; do not put
  `ORDER BY`, `LIMIT`, or a recursive step over `timeline_items`. Lookups by
  id, key, or turn set `KeyFirst`, `Turn`, or `FromTurn` so their cost does not
  grow with the thread's import chunk count; add each new lookup to
  `TestImportedLookupsDoNotEnumerateChunks`.
- Background tool launches remain `running`; a sibling identified by
  `completion_of` carries completion. Use the schema-maintained
  `live_background_active` projection and preserve the distinction between tray
  visibility and queue-blocking top-level work.

## Query and connection rules

- Never use `SELECT *`. Keep list projections explicit and leave heavy
  `payloads.data` and full spans for on-demand reads.
- State partial-index predicates explicitly in queries. SQLite must be able to
  prove terms such as `completion_of <> ''`, `parent_id <> ''`, and
  `source_ref <> ''` from the SQL text.
- A recursive step reads its queue first and joins the table with
  `CROSS JOIN`, keyed by the queued row: no store database has
  `sqlite_stat1`, and without it a plain `JOIN` can drive the step from a
  `thread_id` prefix and read the whole thread per queued row
  (`TestRecursiveWalksProbeTheQueuedKey` pins each walk).
- An `UPDATE ... FROM` a bound list materializes the list
  (`WITH h AS MATERIALIZED (SELECT value FROM json_each(?2))`): joined as
  `json_each`, the planner searches the target's key prefix and scans the
  list for every row (`mirrorTicketMoveSQL`, `TestTheTicketMoveGrowsLinearly`).
- Window sizes, run members and has-more probes use the same timeline
  selection: top-level rows for the main thread, direct children for an agent
  scope. Keep selection separate from wire page shape.
- A read whose duration grows with a thread's history (pages, run members,
  recomputes, whole-thread lists and searches) runs through
  `historyReadSnapshot`, a tracker mirror read that walks a board or a root,
  or reads more than one statement, through `mirrorReadSnapshot`
  (`TestMirrorReadsGoThroughTheSlot`), and other long work on the read pool,
  such as a checkpoint, takes a history read slot before its connection.
  That keeps one read connection free for single-statement reads such as
  provider event handling's lookups (`historyReadSlots`).
- Put connection-scoped PRAGMAs in the DSN. A post-open `Exec` does not cover
  replacement pooled connections. Keep boot verification for required PRAGMAs.
- Each pooled connection keeps its recent statements compiled
  (`stmt_cache.go`). Give a statement that a hot or bulk path repeats one SQL
  text: bind a variable-length list as a JSON array read with `json_each`
  rather than building placeholders per length. Write a LIMIT as a literal
  in the text (`strconv.Itoa`): the planner reads a bound LIMIT, so every
  rebind expires the cached statement. OFFSET may bind;
  `TestStoreSQLNeverBindsLimit` enforces this. For the same reason, bind a
  LIKE pattern, or a value compared with a column that a partial index pins
  to a literal (`items.kind`, `items.parent_id`), with `boundText`, or
  `textParam` for a positional `?N`, not a bare parameter, bind an integer
  compared with a column with `boundInt` or `intParam` (the planner reads
  whether it is 0 or 1), and write a code constant the planner must match
  with `sqlTextLiteral`. The package's tests
  fail on any cached statement of the package that compiles again on its
  next run (`sql_rebind_test.go`, `TestStatementsCompileOnce`). See
  [Connections](../../docs/architecture/sqlite-store.md#connections).
- Add no checkpoint calls outside the cases
  [WAL maintenance](../../docs/architecture/sqlite-store.md#wal-maintenance)
  names. The checkpointer owns WAL checkpoints while the store is open.
- `TruncateCheckpoint` quiesces readers and reports contention through
  `CheckpointResult.Busy`; checking only the error is insufficient. Quiescing
  stalls every read, so it stays at boot and `Close`, never on a sweep.
- Do not run a plain `VACUUM` on the live database; `VACUUM INTO`, which
  `SnapshotTo` uses, is online-safe. Free space is reclaimed by
  `ReclaimFreeSpace` in paced
  `incremental_vacuum` chunks, and an existing database is converted to
  incremental auto-vacuum by `ConvertToIncrementalVacuum`, the last step of
  v119's deferred phase. Read
  [sqlite-store.md](../../docs/architecture/sqlite-store.md#free-space) before
  changing either, or before adding an operation that replaces or reopens the
  database file.

## Testing

Every schema change needs a migration test that proves both shape and behavior.
Query work on timeline, lifecycle, workflow, or restore paths needs result
parity and a plan assertion when index use is part of the contract. Use
`storetest` or a `t.TempDir()` database and never share a database file between
tests. A migrated store is a clone of the package's template (`storetest.Clone`,
or `newTestStore` in this package); `New` on a new path or `":memory:"`
belongs only in a test of opening itself. A migration test starts from
`migrateThrough`, which builds each version once per process.


Remote spawn changes, their restore-preserved issuance counter and revision-specific acknowledgments live in
`spawn_revisions.go`. Owner activity and recovery reads start in
`activity_owners.go` and `owner_reads.go`.
