package git

import "path/filepath"

// keyEpochs tracks per-key invalidation epochs strictly for keys with at least
// one in-flight read or fetch. Maps stay empty at rest, invalidating key A
// never affects key B, and refcounted live-resolved canonical sets per key
// allow ForgetWorktree to discover and invalidate overlapping in-flight alias
// probes without filesystem I/O under the owning mutex. Callers hold their
// owning mutex.
type keyEpochs struct {
	inFlight   map[string]int
	epochs     map[string]uint64
	canonicals map[string]map[string]int
}

func (e *keyEpochs) begin(key, canonical string) uint64 {
	if e.inFlight == nil {
		e.inFlight = make(map[string]int)
	}
	e.inFlight[key]++
	if canonical != "" {
		if e.canonicals == nil {
			e.canonicals = make(map[string]map[string]int)
		}
		set := e.canonicals[key]
		if set == nil {
			set = make(map[string]int, 1)
			e.canonicals[key] = set
		}
		set[canonical]++
	}
	return e.epochs[key]
}

func (e *keyEpochs) current(key string, epoch uint64) bool {
	return e.epochs[key] == epoch
}

func (e *keyEpochs) bump(key string) {
	if e.inFlight[key] > 0 {
		if e.epochs == nil {
			e.epochs = make(map[string]uint64)
		}
		e.epochs[key]++
	}
}

func (e *keyEpochs) matchesActive(seen map[string]struct{}, key string) bool {
	if matchesPathSet(seen, key, "") {
		return true
	}
	for canonical := range e.canonicals[key] {
		if _, ok := seen[canonical]; ok {
			return true
		}
	}
	return false
}

// discoverMatching adds all keys and recorded canonicals of active probes that
// intersect seen. Used in Phase 1 of ForgetWorktree before any deletion pass.
func (e *keyEpochs) discoverMatching(seen map[string]struct{}, add func(string)) {
	for key, count := range e.inFlight {
		if count <= 0 || !e.matchesActive(seen, key) {
			continue
		}
		add(key)
		for canonical := range e.canonicals[key] {
			add(canonical)
		}
	}
}

func (e *keyEpochs) bumpMatching(seen map[string]struct{}) {
	for key, count := range e.inFlight {
		if count <= 0 || !e.matchesActive(seen, key) {
			continue
		}
		if e.epochs == nil {
			e.epochs = make(map[string]uint64)
		}
		e.epochs[key]++
	}
}

func (e *keyEpochs) end(key, canonical string) {
	if canonical != "" {
		if set := e.canonicals[key]; set != nil {
			if set[canonical] <= 1 {
				delete(set, canonical)
			} else {
				set[canonical]--
			}
			if len(set) == 0 {
				delete(e.canonicals, key)
			}
		}
	}
	if e.inFlight[key] <= 1 {
		delete(e.inFlight, key)
		delete(e.epochs, key)
		delete(e.canonicals, key)
		return
	}
	e.inFlight[key]--
}

func (e *keyEpochs) activeCounts() (inFlightCount, epochCount int) {
	return len(e.inFlight), len(e.epochs)
}

// matchesPathSet reports whether key, its filepath.Clean spelling, or its
// previously resolved canonical path belongs to seen, using strictly in-memory
// lookups (zero filesystem I/O under cache mutexes).
func matchesPathSet(seen map[string]struct{}, key, canonical string) bool {
	if _, ok := seen[key]; ok {
		return true
	}
	if cleaned := filepath.Clean(key); cleaned != "." {
		if _, ok := seen[cleaned]; ok {
			return true
		}
	}
	if canonical != "" {
		if _, ok := seen[canonical]; ok {
			return true
		}
	}
	return false
}
