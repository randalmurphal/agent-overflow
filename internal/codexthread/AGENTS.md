# Codex thread lifecycle

This package owns ghost background-row reconciliation, bounded reopen probing
and resume, and cumulative provider thread-cost reads after session creation.

A ghost row's summary rewrite (`ghostSummary`) maps a blank summary to
`Session ended` and appends `sessionEndedSuffix` to any other exactly once.
The suffix is a persisted value; keep its spelling.

Keep cumulative cost separate from the append-only usage ledger. Persist it
after turn settlement with bounded billing follow-ups, reject reads whose `SessionRef` changed during
rollback, and overlay only the ungrouped lifetime query it can answer.

Session creation, event fan-out, rollback policy, queueing, review state,
account switching, and rate limits remain in `internal/app`. Tests use
injected sessions and temporary stores; never start a real provider or read a
real Codex home.
