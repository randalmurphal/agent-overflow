// Package forgeapp owns the forge pumps of one backend: the review pane's
// PR pumps (detail, threads, events and the head pipeline), the Pipelines
// tab's pipeline pumps, the Pull requests page's list pump with its stored
// copy, their CI phases, CI actions and followed job logs, and the CI log
// cache. Every pump is refcounted by connection-tied handles, pauses while
// every handle is hidden, and stamps its frames from one global sequence
// under Service.mu (pump_core.go).
//
// internal/app keeps the bound methods as forwarding shims, binds each
// Event to its channel and emits it. See docs/specs/pull-requests.md and
// docs/architecture/forge-transport.md.
package forgeapp
