package workflowapp

import (
	"context"

	"agent-overflow/internal/store"
	"agent-overflow/internal/workflow/memory"
)

// fakeRuns is a RunControl whose unset methods succeed.
type fakeRuns struct {
	cancel func(itemID string) error
	resume func(ctx context.Context, itemID string) error
}

func (fakeRuns) Ready() error                    { return nil }
func (fakeRuns) ParkDisposition(string) error    { return nil }
func (fakeRuns) ResolveDisposition(string) error { return nil }

func (f fakeRuns) Cancel(itemID string) error {
	if f.cancel == nil {
		return nil
	}
	return f.cancel(itemID)
}

func (f fakeRuns) Resume(ctx context.Context, itemID string) error {
	if f.resume == nil {
		return nil
	}
	return f.resume(ctx, itemID)
}

// fakeMemory is a MemoryPorts built from its three functions.
type fakeMemory struct {
	provenance func(threadID, phaseID string) memory.Provenance
	record     func(store.WorkItem, memory.Provenance, []memory.Draft) (int, error)
	tree       func(store.WorkItem) (MemoryTree, error)
}

func (f fakeMemory) Provenance(threadID, phaseID string) memory.Provenance {
	return f.provenance(threadID, phaseID)
}

func (f fakeMemory) Record(item store.WorkItem, provenance memory.Provenance, drafts []memory.Draft) (int, error) {
	return f.record(item, provenance, drafts)
}

func (f fakeMemory) Tree(item store.WorkItem) (MemoryTree, error) { return f.tree(item) }
