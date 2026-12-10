package workflowapp

import (
	"context"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/memory"
)

// RunControl drives runs through the workflow engine. Each method fails
// when the engine is not ready.
type RunControl interface {
	// Ready reports whether the engine can take a command.
	Ready() error
	ParkDisposition(itemID string) error
	ResolveDisposition(itemID string) error
	Cancel(itemID string) error
	Resume(ctx context.Context, itemID string) error
}

// TriageThreads opens a run's PR follow-up thread, hands it messages and
// deletes one whose kickoff failed.
type TriageThreads interface {
	// Lock serializes opening the triage thread of itemID.
	Lock(itemID string) (unlock func())
	Create(TriageThreadInput) store.Thread
	Send(threadID, message string) error
	// Delete removes a thread whose kickoff failed.
	Delete(threadID string) error
}

// MemoryPorts records and resolves a run's campaign memory.
type MemoryPorts interface {
	// Provenance names the phase session that writes a memory.
	Provenance(threadID, phaseID string) memory.Provenance
	Record(store.WorkItem, memory.Provenance, []memory.Draft) (int, error)
	Tree(store.WorkItem) (MemoryTree, error)
}
