package app

import (
	"testing"

	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/store"
	"agent-overflow/internal/triage"
)

func collectErrorItemUpserts(t *testing.T, app *App, buffer int) chan store.Item {
	t.Helper()

	items := make(chan store.Item, buffer)
	app.setTriageRouter(triage.NewRouter(triage.RouterConfig{Store: app.store, Emit: func(evt eventchan.Event) {
		if evt.Name() != eventchan.ProviderItemEvent {
			return
		}
		event, ok := evt.Data().(triage.ItemStreamEvent)
		if !ok {
			t.Fatalf("provider:item_event payload type = %T, want triage.ItemStreamEvent", evt.Data())
		}
		if event.Action != "upsert" || event.Item == nil {
			return
		}
		item := *event.Item
		if item.Kind == "error" {
			items <- item
		}
	}}))
	return items
}

// itemFromItemStreamEvent peels the upsert payload out of a
// provider:item_event emission. Returns the item and true on a
// well-formed upsert; (zero, false) on any other action or shape so
// tests can decide whether to fail or skip.
func itemFromItemStreamEvent(data any) (store.Item, bool) {
	event, ok := data.(triage.ItemStreamEvent)
	if !ok || event.Action != "upsert" || event.Item == nil {
		return store.Item{}, false
	}
	return *event.Item, true
}
