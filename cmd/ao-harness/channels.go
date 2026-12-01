package main

import (
	"sort"

	"agent-overflow/internal/eventchan"
)

// knownChannels returns every declared event channel's wire spelling, sorted.
// Used by `events channels` and by `events tail|await|count` to warn on
// unrecognized --channel flags (warning-only: harness escape hatches may emit
// caller-named channels).
func knownChannels() []string {
	channels := eventchan.All()
	names := make([]string, 0, len(channels))
	for _, channel := range channels {
		names = append(names, string(channel))
	}
	sort.Strings(names)
	return names
}
