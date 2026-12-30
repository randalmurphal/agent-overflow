package settings

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
)

// Tiered residency: ONE service, three homes (docs/specs/remote-access.md §6,
// "Phase-4 design decisions").
//
// The wire keeps `GetSettings` / `UpdateSettings` and the `Settings` struct
// keeps every field. What moved is where each field's value actually lives:
//
//   - HOST tier stays in settings.json. It configures the backend before
//     identity or the database matter, and must be hand-editable when the UI
//     is unreachable.
//   - USER tier lives in `ui_state` under the reserved scope `user:default`.
//     Real user identities land in phase 8; until then the scope string is the
//     contract, and nothing else may name it.
//   - DEVICE tier lives in the CALLING connection's own `ui_state` bucket;
//     `device:<id>` for a paired device, `client:<id>` for a screen on the
//     local page channel. internal/app derives that string from the
//     connection and hands it here; this package never guesses one.
//
// The split is driven entirely by tierByKey, so retiering a key relocates its
// storage and nothing else has to be told.
//
// STORAGE FORMAT. One `ui_state` row per settings key, the key spelled
// EXACTLY as the settings JSON key ("notifyDesktop", "soundVolume", …) and the
// value the JSON encoding of the typed field. The store stays opaque: typed
// validation happens in this package before the write, which is what §6's
// "typed validation over the same store" means.
//
// The device buckets also hold the view-state rows the frontend's appStorage
// persisted here before it moved to the frontend's own localStorage
// (frontend/src/lib/stores/appStorage.ts reads its bucket once to migrate
// them). Those legacy keys are either namespaced with a colon
// (`sidebar:width`, `reviewScope:<threadID>`, `branch-mru:<projectID>`, …) or
// one of the three flat names `paneLayout`, `reviewTreeVisible` and
// `reviewTreeWidth`. No settings JSON key contains a colon, and none of those
// three names is a Settings field, so a settings read never picks up a legacy
// row. A future settings key would have to be spelled one of those three
// names to collide, which is what the tier map's review makes visible.
//
// A store-less Service keeps every tier in the file, which is the pre-phase-4
// behaviour. That is not a fallback nobody meant: internal/boot (boot.go,
// desktop.go) constructs one before the database exists to read the bind and window
// settings at boot, and a settings file is a complete answer for host keys.

// UserScope is the reserved `ui_state` scope holding the user tier until
// phase 8 introduces real user identities (§6). Exported because the app
// layer's scope derivation must keep `user:` out of the buckets a connection
// can name, and two spellings of one contract is one too many.
const UserScope = "user:default"

// TierStore is the `ui_state` residency behind the user and device tiers.
// *store.Store satisfies it; this package declares the interface so it stays
// free of a database dependency.
type TierStore interface {
	GetUIState(scope string) (map[string]string, error)
	SetUIState(scope string, entries map[string]string) error
}

// AttachTierStore moves the user and device tiers out of settings.json and
// into store, then seeds them from whatever the file still holds.
//
// backendBucket is the `ui_state` bucket of the BACKEND MACHINE's own screen
// (`client:<EnsureClientIDIn dbDir>`). It is where the file's device-tier
// values are seeded, and where a device-tier write with no caller behind it
// lands: a write nobody can attribute is still a write somebody made, and
// dropping it would be worse than putting it on this machine's own screen.
//
// Called once, at boot, before anything reads settings. Seeding failures log
// and continue: the worst case is a preference reverting to its default,
// which is not worth failing a boot over.
func (s *Service) AttachTierStore(store TierStore, backendBucket string) {
	if store == nil {
		return
	}
	s.mu.Lock()
	s.store = store
	s.backendBucket = backendBucket
	s.mu.Unlock()
	// The cached snapshot predates the store, so its user half came from the
	// file. Drop it rather than serve it.
	s.InvalidateTierCache()

	s.seedTiers()
}

// InvalidateTierCache drops the cached snapshot, so the next read rebuilds the
// user tier from the store.
//
// The FILE half of that cache invalidates itself (Get compares the file's
// size and modification time on every read) but a `ui_state` row can move
// without the file moving at all. So a writer that reaches the table AROUND
// this service owes the service this call. There is exactly one: the harness
// reset, which drops every scope wholesale (Store.ClearUIState).
func (s *Service) InvalidateTierCache() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cached = nil
	s.cachedState = fileState{}
	s.cachedPromptFiles = nil
}

// Caller is this service seen from one connection: the same settings, with
// the device tier resolved out of THAT caller's bucket, over THAT caller's
// device-class defaults (classdefaults.go).
//
// The bucket is empty for a caller with no device of its own: an in-process
// saga, a test, a tool holding the launch credential. Such a caller reads the
// class defaults, because it has no screen whose preferences it could be
// asking for, and its writes land in the backend machine's own bucket.
type Caller struct {
	svc    *Service
	bucket string
}

// For binds the service to one caller's device bucket. `For("")` is the
// backend's own view, which is what the bucket-free Service methods use.
func (s *Service) For(bucket string) Caller {
	return Caller{svc: s, bucket: bucket}
}

// BackendScreen binds the service to the BACKEND MACHINE's own screen: the
// bucket AttachTierStore was given.
//
// It is for backend code that acts on that screen and no other: today, the
// host-side OS-notification sender, which presents on the machine this
// process runs on (in-process on macOS and Linux, bridged to the Windows
// launcher on WSL; one machine either way). `For("")` would answer device
// DEFAULTS there, silently ignoring the preferences the user set on the very
// screen being interrupted.
//
// It is NOT a general-purpose "the device tier, globally". A key that has no
// screen behind it does not belong in the device tier at all (§6's retiering
// rule, and the note on backgroundGitFetch in tier.go). Reach for this only
// when the caller can name the screen it is acting on and that screen is
// this machine's.
//
// A store-less service, or one whose backend bucket never resolved, answers
// the same defaults `For("", DeviceDesktop)` would: no bucket, no
// preferences, no failure.
//
// The class is DESKTOP because that is what this screen is: the machine
// running the backend, presenting in its own window (or through the Windows
// launcher, which is the same machine).
func (s *Service) BackendScreen() Caller {
	s.mu.RLock()
	bucket := s.backendBucket
	s.mu.RUnlock()
	return s.For(bucket)
}

// Get returns the settings this caller sees: the shared host+user snapshot
// with its own device slice overlaid.
func (c Caller) Get() Settings {
	return c.svc.getFor(c.bucket)
}

// Update applies a partial patch, routing each key to its tier's storage, and
// returns the caller's own view of the result.
func (c Caller) Update(patch map[string]any) (Settings, error) {
	return c.svc.update(c.bucket, patch)
}

func (s *Service) getFor(bucket string) Settings {
	s.promoteRetieredKeys(bucket)
	current := s.Get()
	s.mu.RLock()
	store := s.store
	s.mu.RUnlock()
	if store == nil || bucket == "" {
		return current
	}
	current = overlayScope(current, store, bucket, TierDevice)
	return sanitizeLoadedSettings(current)
}

// retieredKeys names every settings key whose TIER has changed since it
// shipped, mapping the key to the tier its value was written under BEFORE
// the move. tierByKey already says where it lives now.
//
// The table exists because retiering relocates storage (see this file's
// opening note): the moment a key's tier changes, applyRows stops decoding
// the row it already has, and the user watches the app forget a preference
// they set. seedTiers covers the file → scope direction and nothing else,
// so a scope → scope move needs its own one-shot.
//
// An empty table is the ordinary state. Add a row in the same change that
// moves the key, annotated `//ao:compat-expire <version>` two releases past
// the first release that ships the move, and delete it when that version is
// reached: the value has been promoted by then, and the row costs one store
// read per process (docs/architecture/conventions.md, Compatibility shims).
var retieredKeys = map[string]Tier{}

// scopeForTier answers the `ui_state` scope a tier's values live in, seen
// from one caller. TierHost has none: it persists in settings.json, and
// seedTiers is what moves a file value into a scope.
func scopeForTier(tier Tier, bucket string) string {
	switch tier {
	case TierUser:
		return UserScope
	case TierDevice:
		return bucket
	case TierHost:
	}
	return ""
}

// promoteRetieredKeys moves the value a retiered key still holds under its
// OLD residency into its new one, at most once per bucket per process.
//
// It runs from getFor, a READ, rather than from boot, and that placement
// is forced by where a device-tier value actually is. A device row lives in
// the CALLING SCREEN's bucket, and the desktop webview's bucket is keyed on
// the browser profile's own durable id (internal/app's uiStateScope), which
// nothing at boot can enumerate. So the first read from a screen still
// holding the old row is the only moment the value is reachable, and the
// promotion has to happen there or not at all.
//
// It follows seedTiers' rules, for seedTiers' reasons: never overwrite an
// existing destination row (a value the user has since set outranks one they
// set before the move), log and continue on every failure (a preference
// reverting to its default is not worth failing a read over), and leave the
// old row where it is (applyRows filters by tier, so it is inert, and
// deleting it would make a downgrade lose the value twice).
//
// Two screens that disagreed about a device-tier value cannot both win a key
// that is now one person's answer: whichever reads first supplies it. That is
// the move being real rather than a bug in it.
func (s *Service) promoteRetieredKeys(bucket string) {
	s.promoteKeys(bucket, retieredKeys)
}

// promoteKeys is promoteRetieredKeys for the given table, so tests can drive
// a move while retieredKeys is empty.
func (s *Service) promoteKeys(bucket string, retiered map[string]Tier) {
	if len(retiered) == 0 || bucket == "" {
		return
	}
	s.mu.Lock()
	if s.store == nil || s.retieredSettled || s.retieredBuckets[bucket] {
		s.mu.Unlock()
		return
	}
	if s.retieredBuckets == nil {
		s.retieredBuckets = make(map[string]bool, 1)
	}
	s.retieredBuckets[bucket] = true
	store := s.store
	s.mu.Unlock()

	// One read per distinct scope, however many keys name it. Reads are
	// memoized rather than repeated because a scope answers every key at
	// once and this runs on a read path.
	scopes := map[string]map[string]string{}
	read := func(scope string) map[string]string {
		if rows, ok := scopes[scope]; ok {
			return rows
		}
		rows, err := store.GetUIState(scope)
		if err != nil {
			log.Printf("settings: read %q before promoting a retiered key: %v", scope, err)
			rows = nil
		}
		scopes[scope] = rows
		return rows
	}

	writes := map[string]map[string]string{}
	settled := true
	for key, was := range retiered {
		now, ok := TierForKey(key)
		if !ok {
			// An unclassified key has no destination. tier.go's totality
			// test would have caught this already; say so rather than
			// promoting into nowhere.
			log.Printf("settings: retiered key %q is not classified", key)
			continue
		}
		to := scopeForTier(now, bucket)
		from := scopeForTier(was, bucket)
		if to == "" || from == "" || to == from {
			continue
		}
		if _, taken := read(to)[key]; taken {
			continue
		}
		// This key still has nothing in its new home, so a bucket nobody has
		// read yet could still be carrying it.
		settled = false
		value, held := read(from)[key]
		if !held {
			continue
		}
		entries := writes[to]
		if entries == nil {
			entries = map[string]string{}
			writes[to] = entries
		}
		entries[key] = value
	}

	moved := false
	for scope, entries := range writes {
		if err := store.SetUIState(scope, entries); err != nil {
			log.Printf("settings: promote %d retiered key(s) into %q: %v", len(entries), scope, err)
			continue
		}
		moved = true
		log.Printf("settings: promoted %d retiered key(s) into %s", len(entries), scope)
	}

	s.mu.Lock()
	if settled {
		// Every retiered key already answers from its new home, so no bucket
		// can be holding anything and no later read needs to look.
		s.retieredSettled = true
	}
	if moved {
		// The cached snapshot's user half predates the rows just written.
		s.cached = nil
	}
	s.mu.Unlock()
}

// fileResident reports whether a settings key persists in settings.json.
// With no store attached every key does, which is the pre-phase-4 service.
// Must be called with s.mu held.
func (s *Service) fileResident(key string) bool {
	if s.store == nil {
		return true
	}
	tier, ok := TierForKey(key)
	// An unclassified key is host-tier and false, the same fail-closed answer
	// TierForKey gives everywhere else: a key nobody placed keeps persisting
	// where every key used to.
	return !ok || tier == TierHost
}

// overlayScope returns current with the rows of one `ui_state` scope applied
// over it, keeping only keys belonging to want.
//
// A read failure logs and answers the input unchanged: a device whose bucket
// is briefly unreadable renders on defaults rather than failing the RPC that
// asked.
func overlayScope(current Settings, store TierStore, scope string, want Tier) Settings {
	rows, err := store.GetUIState(scope)
	if err != nil {
		log.Printf("settings: read %s tier from %q: %v", want, scope, err)
		return current
	}
	applyRows(&current, rows, want)
	return current
}

// applyRows decodes the rows belonging to want onto target.
//
// One object unmarshal for the whole batch, because json.Unmarshal into an
// existing struct writes only the fields the object names. A batch that fails
// is retried key by key so ONE hand-edited row cannot cost every other
// preference in the bucket.
func applyRows(target *Settings, rows map[string]string, want Tier) {
	if len(rows) == 0 {
		return
	}
	// Assemble the JSON object directly from the already-encoded row values,
	// avoiding an intermediate map[string]json.RawMessage and json.Marshal pass.
	size := 2
	matched := 0
	for key, value := range rows {
		if tier, ok := TierForKey(key); !ok || tier != want {
			continue
		}
		matched++
		size += len(key) + len(value) + 4
	}
	if matched == 0 {
		applyLegacyNotifyRows(target, rows, want)
		return
	}
	buf := make([]byte, 0, size)
	buf = append(buf, '{')
	first := true
	for key, value := range rows {
		if tier, ok := TierForKey(key); !ok || tier != want {
			continue
		}
		if !first {
			buf = append(buf, ',')
		}
		first = false
		buf = strconv.AppendQuote(buf, key)
		buf = append(buf, ':')
		buf = append(buf, value...)
	}
	buf = append(buf, '}')
	if err := json.Unmarshal(buf, target); err == nil {
		applyLegacyNotifyRows(target, rows, want)
		return
	}
	for key, value := range rows {
		if tier, ok := TierForKey(key); !ok || tier != want {
			continue
		}
		buf = buf[:0]
		buf = append(buf, '{')
		buf = strconv.AppendQuote(buf, key)
		buf = append(buf, ':')
		buf = append(buf, value...)
		buf = append(buf, '}')
		if err := json.Unmarshal(buf, target); err != nil {
			log.Printf("settings: drop unreadable %s row %q: %v", want, key, err)
		}
	}
	applyLegacyNotifyRows(target, rows, want)
}

// applyLegacyNotifyRows preserves pre-collapse mutes from the 7 retired
// per-kind device keys until the screen saves a value under the 3 category
// keys. A multi-kind category is muted only when EVERY legacy kind in that
// category was off, so muting e.g. app-update notices never silently drops
// error alerts and muting workflow attention never silently drops approvals.
//
//ao:compat-expire v0.1.3
func applyLegacyNotifyRows(target *Settings, rows map[string]string, want Tier) {
	if want != TierDevice {
		return
	}
	if _, hasNew := rows["notifyFinished"]; !hasNew && rows["notifyTurnComplete"] == "false" {
		target.NotifyFinished = false
	}
	if _, hasNew := rows["notifyNeedsYou"]; !hasNew &&
		rows["notifyApprovalNeeded"] == "false" &&
		rows["notifyThreadAttention"] == "false" &&
		rows["notifyWorkflowAttention"] == "false" {
		target.NotifyNeedsYou = false
	}
	if _, hasNew := rows["notifyProblems"]; !hasNew &&
		rows["notifyError"] == "false" &&
		rows["notifyProviderSignedOut"] == "false" &&
		rows["notifyAppUpdate"] == "false" {
		target.NotifyProblems = false
	}
}

// persistScope writes the changed keys of one tier into its scope. Values are
// taken from the post-write per-key projection, so what lands in a row is
// exactly what the validated struct encodes.
//
// A key restored to its default writes a row holding the default rather than
// deleting one. That is the opposite of settings.json's sparse rule and it is
// deliberate: an absent row is what SEEDING treats as "not migrated yet", so
// deleting one would let the next boot re-seed the stale file value over a
// preference the user just cleared.
//
// A key the projection omits (an omitempty field at its zero value, such as
// a list emptied by the write) is written as that zero value's own encoding
// (rowValue), never as an empty row, which no read could decode.
func (s *Service) persistScope(store TierStore, scope string, keys []string, current Settings, values map[string]string) error {
	if scope == "" {
		return fmt.Errorf("settings: no %d-key scope to write to", len(keys))
	}
	entries := make(map[string]string, len(keys))
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			var err error
			if value, err = rowValue(current, key); err != nil {
				return fmt.Errorf("settings: persist %q: %w", scope, err)
			}
		}
		entries[key] = value
	}
	if err := store.SetUIState(scope, entries); err != nil {
		return fmt.Errorf("settings: persist %q: %w", scope, err)
	}
	return nil
}

// seedTiers is the one-shot move of the user- and device-tier values that
// settings.json still holds into their new scopes: user values into
// UserScope, device values into the backend machine's own screen bucket.
// Other devices start from the defaults, exactly as §6 says.
//
// The pattern migrateUIStateFromSettings set: never overwrite an existing
// row, log and continue on every failure. Idempotent by that rule alone (a
// key with a row is a key already migrated) so no marker is needed and a
// re-seed cannot resurrect a value the user has since changed.
//
// The file's copies are deliberately left where they are. loadFromFile
// ignores a non-host key once a store is attached, and the next write that
// moves a host key drops them for free, because writeSparse emits only what
// is still file-resident.
func (s *Service) seedTiers() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("settings: read %s for tier seeding: %v", s.path, err)
		}
		return
	}
	// The raw object names what the FILE actually carries; the typed load
	// beside it sanitizes those values, so a hand-edited file cannot seed a
	// value Update would have refused.
	var raw map[string]json.RawMessage
	loaded := copyDefaults()
	if err := json.Unmarshal(data, &raw); err != nil {
		log.Printf("settings: parse %s for tier seeding: %v", s.path, err)
		return
	}
	if err := json.Unmarshal(data, &loaded); err != nil {
		log.Printf("settings: decode %s for tier seeding: %v", s.path, err)
		return
	}
	// Preserve pre-collapse mutes stored in settings.json under the retired
	// 7-kind keys when seeding into the backend screen's device bucket.
	//ao:compat-expire v0.1.3
	rawStr := make(map[string]string, len(raw))
	for k, v := range raw {
		rawStr[k] = string(v)
	}
	applyLegacyNotifyRows(&loaded, rawStr, TierDevice)
	values, err := keyValues(sanitizeLoadedSettings(loaded))
	if err != nil {
		log.Printf("settings: project file for tier seeding: %v", err)
		return
	}

	s.mu.RLock()
	store, backendBucket := s.store, s.backendBucket
	s.mu.RUnlock()
	if store == nil {
		return
	}

	defaults := defaultKeyValues()
	for _, target := range []struct {
		tier  Tier
		scope string
	}{
		{TierUser, UserScope},
		{TierDevice, backendBucket},
	} {
		if target.scope == "" {
			log.Printf("settings: no scope to seed the %s tier into", target.tier)
			continue
		}
		existing, err := store.GetUIState(target.scope)
		if err != nil {
			log.Printf("settings: read %q before seeding: %v", target.scope, err)
			continue
		}
		entries := make(map[string]string, len(raw))
		for key := range raw {
			if tier, ok := TierForKey(key); !ok || tier != target.tier {
				continue
			}
			if _, taken := existing[key]; taken {
				continue
			}
			value, ok := values[key]
			if !ok || value == defaults[key] {
				continue
			}
			entries[key] = value
		}
		if target.tier == TierDevice {
			// Also seed migrated category keys derived from retired 7-kind keys
			// in settings.json (which were not named directly in raw).
			//ao:compat-expire v0.1.3
			for _, key := range []string{"notifyNeedsYou", "notifyFinished", "notifyProblems"} {
				if _, taken := existing[key]; taken {
					continue
				}
				if _, already := entries[key]; already {
					continue
				}
				if value, ok := values[key]; ok && value != defaults[key] {
					entries[key] = value
				}
			}
		}
		if len(entries) == 0 {
			continue
		}
		if err := store.SetUIState(target.scope, entries); err != nil {
			log.Printf("settings: seed the %s tier into %q: %v", target.tier, target.scope, err)
			continue
		}
		log.Printf("settings: seeded %d %s-tier key(s) into %s", len(entries), target.tier, target.scope)
	}

	// The snapshot taken before seeding held defaults for everything just
	// written.
	s.mu.Lock()
	s.cached = nil
	s.mu.Unlock()
}
